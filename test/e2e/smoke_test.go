//go:build product_e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"
	sigsyaml "sigs.k8s.io/yaml"

	agenticv1alpha1 "github.com/openshift/lightspeed-agentic-operator/api/v1alpha1"
	"github.com/openshift/lightspeed-agentic-operator/test/models"
)

const (
	smokeAgentName  = "e2e-smoke-agent"
	smokeLLMName    = "e2e-smoke-llm"
	smokeSecretName = "e2e-smoke-secret"
	// Keep a failed sandbox Pod for classification and diagnostics. Deleting
	// the AgenticRun removes it.
	preserveSandboxAnnotation = "agentic.openshift.io/preserve-sandbox"
	runLabel                  = "agentic.openshift.io/run"
	defaultSmokeTimeout       = 8 * time.Minute
	// createTimeout bounds each Create call: the e2e REST config sets no
	// request timeout, and a stalled call would block the whole matrix.
	createTimeout = 2 * time.Minute
)

// TestModelSmoke runs one analysis-only AgenticRun per (route, model) pair
// from test/models/model-versions.yaml against the single smoke-tagged
// scenario. Scenario setup and cleanup run once around the whole matrix.
func TestModelSmoke(t *testing.T) {
	scenariosDir := os.Getenv("E2E_SCENARIOS_DIR")
	if scenariosDir == "" {
		t.Fatal("E2E_SCENARIOS_DIR must be set (path to cloned rhobs/troubleshooting-scenarios)")
	}
	versionsPath := envOr("E2E_MODEL_VERSIONS", filepath.Join("..", "models", "model-versions.yaml"))
	historyPath := envOr("E2E_MODEL_HISTORY", filepath.Join("..", "models", "model-history.yaml"))
	timeout, err := smokeTimeout(os.Getenv("E2E_SMOKE_TIMEOUT"))
	if err != nil {
		t.Fatal(err)
	}

	// Everything that can fail without touching the cluster happens first.
	versions, err := os.ReadFile(versionsPath)
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := models.Parse(versions)
	if err != nil {
		t.Fatalf("%s: %v", versionsPath, err)
	}
	routes := splitCSVTrim(os.Getenv("E2E_SMOKE_ROUTES"))
	matrix, err := filterMatrix(catalog.SmokeMatrix(), routes)
	if err != nil {
		t.Fatalf("%s: %v", versionsPath, err)
	}
	if len(routes) > 0 {
		t.Logf("E2E_SMOKE_ROUTES limits this run to %v; the summary marks it as partial", routes)
	}
	if err := uniqueArtifactDirs(matrix); err != nil {
		t.Fatal(err)
	}
	sc, err := singleScenario(discoverScenarios(t, scenariosDir))
	if err != nil {
		t.Fatal(err)
	}
	creds, err := smokeCredentials(matrix, os.Getenv)
	if err != nil {
		t.Fatalf("smoke credentials missing; no route is skipped:\n%v", err)
	}
	settings := providerSettingsFromEnv()
	t.Logf("Smoke matrix: %d entries, scenario %s, timeout %s", len(matrix), sc.Name, timeout)

	c := newClient(t)
	clientset := newClientset(t)

	var results []models.Run
	t.Cleanup(func() { writeSmokeSummary(t, versions, historyPath, routes, results) })

	createSmokePolicy(t, c)

	cleanupScript := filepath.Join(sc.Dir, "cleanup.sh")
	t.Cleanup(func() {
		if err := runScenarioScript(t, cleanupScript, 2*time.Minute, true); err != nil {
			t.Errorf("cleanup.sh: %v", err)
		}
	})
	// Alert-driven setup waits for the pod, CrashLoopBackOff and the firing
	// alert; allow the same 20m budget as a product-e2e scenario.
	if err := runScenarioScript(t, filepath.Join(sc.Dir, "setup.sh"), 20*time.Minute, false); err != nil {
		for _, pair := range matrix {
			results = append(results, models.Run{
				Date: time.Now().UTC().Format(time.DateOnly), Route: pair.Route, Model: pair.Model,
				Result: models.ResultFailed, FailureClass: models.FailureProduct, Reason: "scenario setup failed",
			})
		}
		t.Fatalf("setup.sh failed: %v", err)
	}

	for i, pair := range matrix {
		t.Run(pair.Route+"/"+pair.Model, func(t *testing.T) {
			entry := smokeEntry{
				index: i, pair: pair, creds: creds[pair.Route], settings: settings,
				scenario: sc, timeout: timeout, c: c, clientset: clientset,
				artifactDir: smokeArtifactDir(os.Getenv("ARTIFACT_DIR"), pair),
			}
			result := entry.run(t)
			results = append(results, result)
			if result.Result != models.ResultPassed {
				t.Errorf("%s/%s failed (%s): %s", pair.Route, pair.Model, result.FailureClass, result.Reason)
			}
		})
	}
}

// filterMatrix keeps the pairs of the explicitly selected routes (local runs
// only; CI runs the whole matrix). An empty selection keeps every pair.
func filterMatrix(matrix []models.Pair, routes []string) ([]models.Pair, error) {
	if len(matrix) == 0 {
		return nil, errors.New("no smoke-enabled routes")
	}
	if len(routes) == 0 {
		return matrix, nil
	}
	selected := map[string]bool{}
	for _, r := range routes {
		selected[r] = false
	}
	var kept []models.Pair
	for _, p := range matrix {
		if _, ok := selected[p.Route]; ok {
			kept = append(kept, p)
			selected[p.Route] = true
		}
	}
	var unknown []string
	for r, found := range selected {
		if !found {
			unknown = append(unknown, r)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return nil, fmt.Errorf("E2E_SMOKE_ROUTES names routes that are not smoke-enabled: %v", unknown)
	}
	return kept, nil
}

// uniqueArtifactDirs rejects matrices where two entries would share an
// artifact directory after model IDs are made filesystem-safe (for example
// "org/model" and "org:model"): each entry deletes its directory first.
func uniqueArtifactDirs(matrix []models.Pair) error {
	seen := map[string]models.Pair{}
	for _, p := range matrix {
		dir := smokeArtifactDir("/", p)
		if prev, ok := seen[dir]; ok {
			return fmt.Errorf("models %q and %q on route %s share the artifact directory %s", prev.Model, p.Model, p.Route, dir)
		}
		seen[dir] = p
	}
	return nil
}

// singleScenario enforces that smoke discovery matched exactly one scenario.
func singleScenario(scenarios []discoveredScenario) (discoveredScenario, error) {
	if len(scenarios) != 1 {
		names := make([]string, len(scenarios))
		for i, s := range scenarios {
			names[i] = s.Name
		}
		return discoveredScenario{}, fmt.Errorf("smoke discovery must match exactly one scenario, matched %d: %v", len(scenarios), names)
	}
	return scenarios[0], nil
}

func smokeTimeout(value string) (time.Duration, error) {
	if value == "" {
		return defaultSmokeTimeout, nil
	}
	d, err := time.ParseDuration(value)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("invalid E2E_SMOKE_TIMEOUT %q", value)
	}
	return d, nil
}

// smokeCredentials reads the credentials for every route in the matrix and
// reports every missing or unreadable input at once.
func smokeCredentials(matrix []models.Pair, getenv func(string) string) (map[string]providerCredentials, error) {
	creds := map[string]providerCredentials{}
	var problems []string
	keyFile := func(route, env string) []byte {
		path := getenv(env)
		if path == "" {
			problems = append(problems, fmt.Sprintf("%s: %s is not set", route, env))
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: cannot read %s: %v", route, env, err))
			return nil
		}
		if len(bytes.TrimSpace(data)) == 0 {
			problems = append(problems, fmt.Sprintf("%s: %s points to an empty file", route, env))
			return nil
		}
		return data
	}
	required := func(route string, envs ...string) {
		for _, env := range envs {
			if getenv(env) == "" {
				problems = append(problems, fmt.Sprintf("%s: %s is not set", route, env))
			}
		}
	}
	for _, pair := range matrix {
		route := pair.Route
		if _, done := creds[route]; done {
			continue
		}
		var cred providerCredentials
		switch route {
		case "claude", "gemini":
			cred.Key = keyFile(route, "VERTEX_PROVIDER_KEY_PATH")
			required(route, "VERTEX_PROJECT_ID")
		case "openai":
			cred.Key = keyFile(route, "OPENAI_PROVIDER_KEY_PATH")
		case "azure-openai":
			cred.Key = keyFile(route, "AZUREOPENAI_PROVIDER_KEY_PATH")
			required(route, "AZURE_OPENAI_ENDPOINT")
		case "anthropic":
			cred.Key = keyFile(route, "ANTHROPIC_PROVIDER_KEY_PATH")
		case "bedrock-claude", "bedrock-openai":
			required(route, "BEDROCK_AWS_ACCESS_KEY_ID", "BEDROCK_AWS_SECRET_ACCESS_KEY")
			cred.BedrockAccessKey = getenv("BEDROCK_AWS_ACCESS_KEY_ID")
			cred.BedrockSecretKey = getenv("BEDROCK_AWS_SECRET_ACCESS_KEY")
		default:
			problems = append(problems, fmt.Sprintf("%s: no credential mapping for route", route))
		}
		creds[route] = cred
	}
	if len(problems) > 0 {
		sort.Strings(problems)
		return nil, errors.New(strings.Join(problems, "\n"))
	}
	return creds, nil
}

var unsafePathChars = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// smokeArtifactDir returns $ARTIFACT_DIR/smoke/<route>/<model>, or empty when
// ARTIFACT_DIR is unset. Model IDs are made filesystem-safe.
func smokeArtifactDir(base string, pair models.Pair) string {
	if base == "" {
		return ""
	}
	model := unsafePathChars.ReplaceAllString(pair.Model, "_")
	if model == "" || model == "." || model == ".." {
		model = "_"
	}
	return filepath.Join(base, "smoke", pair.Route, model)
}

func envOr(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func newClientset(t *testing.T) kubernetes.Interface {
	t.Helper()
	cfg, err := e2eRESTConfig()
	if err != nil {
		t.Fatalf("build REST config: %v", err)
	}
	clientset, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatalf("create Kubernetes client: %v", err)
	}
	return clientset
}

// createSmokePolicy approves analysis automatically and nothing else, so each
// run stops at Proposed waiting for execution approval.
func createSmokePolicy(t *testing.T, c client.Client) {
	t.Helper()
	policy := &agenticv1alpha1.ApprovalPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
		Spec: agenticv1alpha1.ApprovalPolicySpec{
			Stages: []agenticv1alpha1.ApprovalPolicyStage{
				{Name: agenticv1alpha1.SandboxStepAnalysis, Approval: agenticv1alpha1.ApprovalModeAutomatic},
			},
		},
	}
	cleanup(t, c, policy.DeepCopy())
	ctx, cancel := context.WithTimeout(context.Background(), createTimeout)
	defer cancel()
	if err := c.Create(ctx, policy); err != nil {
		t.Fatalf("create approval policy: %v", err)
	}
	t.Cleanup(func() { cleanup(t, c, policy) })
}

// runScenarioScript runs a scenario script. Only an optional script that
// does not exist is skipped; any other stat error is returned.
func runScenarioScript(t *testing.T, path string, timeout time.Duration, optional bool) error {
	t.Helper()
	if _, err := os.Stat(path); err != nil {
		if optional && errors.Is(err, os.ErrNotExist) {
			t.Logf("Skipping %s: not present", filepath.Base(path))
			return nil
		}
		return err
	}
	t.Logf("Running %s", path)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bash", path)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

type smokeEntry struct {
	index       int
	pair        models.Pair
	creds       providerCredentials
	settings    providerSettings
	scenario    discoveredScenario
	timeout     time.Duration
	c           client.Client
	clientset   kubernetes.Interface
	artifactDir string
}

// artifactDirForRun returns the directory an entry writes to. Normally the
// entry's own directory, emptied first so a previous run's files (for example
// otel-sandbox.json) never become evidence for this entry. If the reset
// fails, an exclusively created run-stamped sibling is used instead of
// failing the entry: a new empty directory has the same guarantee, and
// diagnostics are worth more than a clean directory hierarchy. If the
// fallback cannot be created either, "" is returned and the entry runs
// without file artifacts rather than risk stale evidence.
func artifactDirForRun(dir string, resetErr error) (string, error) {
	if resetErr == nil {
		return dir, nil
	}
	return os.MkdirTemp(filepath.Dir(dir), filepath.Base(dir)+"-run-*")
}

// run creates the entry's Secret, LLMProvider, Agent and AgenticRun, waits
// for the analysis, collects diagnostics and deletes everything it created
// before returning.
// result is a named return so the deferred duration reaches the caller.
func (e smokeEntry) run(t *testing.T) (result models.Run) {
	start := time.Now()
	if e.artifactDir != "" {
		orig := e.artifactDir
		resetErr := os.RemoveAll(e.artifactDir)
		fallback, fallbackErr := artifactDirForRun(e.artifactDir, resetErr)
		switch {
		case resetErr == nil:
		case fallbackErr != nil:
			e.artifactDir = ""
			t.Logf("reset %s: %v; fallback directory: %v; running without file artifacts", orig, resetErr, fallbackErr)
		default:
			e.artifactDir = fallback
			t.Logf("reset %s: %v; writing artifacts to %s instead", orig, resetErr, e.artifactDir)
		}
	}
	result = models.Run{
		Date: start.UTC().Format(time.DateOnly), Route: e.pair.Route, Model: e.pair.Model,
		Result: models.ResultFailed, FailureClass: models.FailureProduct,
	}
	defer func() {
		result.DurationSeconds = int64(time.Since(start).Round(time.Second).Seconds())
		e.writeJSON(t, "result.json", result)
	}()

	spec, secretData, err := buildProviderSpec(e.pair.Route, e.pair.Model, smokeSecretName, e.creds, e.settings)
	if err != nil {
		result.Reason = err.Error()
		return result
	}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: smokeSecretName, Namespace: testNS}, Data: secretData}
	llm := &agenticv1alpha1.LLMProvider{ObjectMeta: metav1.ObjectMeta{Name: smokeLLMName}, Spec: spec}
	agent := &agenticv1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: smokeAgentName},
		Spec:       agenticv1alpha1.AgentSpec{LLMProvider: agenticv1alpha1.LLMProviderReference{Name: smokeLLMName}, Model: e.pair.Model},
	}
	run := e.newRun()

	// Delete in dependency order before the next entry starts: the run (and
	// its preserved sandbox) first, then its agent, provider and Secret.
	owned := []client.Object{run, agent, llm, secret}
	for _, obj := range owned {
		cleanup(t, e.c, obj.DeepCopyObject().(client.Object))
	}
	defer func() {
		cleanup(t, e.c, owned...)
		e.waitForSandboxRemoval(t, run)
	}()

	ctx := context.Background()
	for _, obj := range []client.Object{secret, llm, agent, run} {
		createCtx, cancelCreate := context.WithTimeout(ctx, createTimeout)
		err := e.c.Create(createCtx, obj)
		cancelCreate()
		if err != nil {
			result.Reason = fmt.Sprintf("create %T %s: %v", obj, obj.GetName(), err)
			return result
		}
	}
	t.Logf("AgenticRun %s created for %s/%s", run.Name, e.pair.Route, e.pair.Model)

	// One deadline covers both the status poll and the AnalysisResult check.
	entryCtx, cancel := context.WithTimeout(ctx, e.timeout)
	defer cancel()
	updated, timedOut, observeErr := e.waitForAnalysis(entryCtx, run.Name)
	phase := agenticv1alpha1.DerivePhase(updated.Status.Conditions)
	var resultErr error
	if done, note := analysisDone(updated.Status.Conditions); observeErr == nil && done {
		resultErr = e.ownedAnalysisResult(entryCtx, run.UID)
		switch {
		case entryCtx.Err() != nil:
			// A check that returns after the deadline does not count.
			timedOut = true
		case resultErr == nil:
			result.Result, result.FailureClass, result.Reason = models.ResultPassed, "", note
		}
	}

	logs := e.collectDiagnostics(t, run)
	if result.Result == models.ResultPassed {
		t.Logf("PASS: %s/%s reached %s", e.pair.Route, e.pair.Model, phase)
		return result
	}
	if observeErr != nil {
		// The run was never read, so neither the deadline nor the provider
		// can be blamed.
		result.Reason = truncate("cannot read AgenticRun: "+observeErr.Error(), 300)
		return result
	}
	result.FailureClass = models.Classify(models.Evidence{Conditions: conditionText(updated.Status.Conditions), Logs: logs}, timedOut)
	switch {
	case timedOut:
		result.Reason = fmt.Sprintf("pass criteria not met within %s (phase %s)", e.timeout, phase)
	case resultErr != nil:
		result.Reason = resultErr.Error()
	default:
		result.Reason = fmt.Sprintf("phase %s", phase)
	}
	if msg := failureMessage(updated.Status.Conditions); msg != "" {
		result.Reason += ": " + msg
	}
	result.Reason = truncate(result.Reason, 300)
	return result
}

func (e smokeEntry) newRun() *agenticv1alpha1.AgenticRun {
	var tools agenticv1alpha1.ToolsSpec
	for _, s := range e.scenario.Spec.Tools.Skills {
		tools.Skills = append(tools.Skills, agenticv1alpha1.SkillsSource{Image: s.Image, Paths: s.Paths})
	}
	step := agenticv1alpha1.AgenticRunStep{Agent: smokeAgentName}
	return &agenticv1alpha1.AgenticRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("e2e-smoke-%d", e.index),
			Namespace: testNS,
			Annotations: map[string]string{
				preserveSandboxAnnotation:                 "true",
				"e2e.lightspeed.openshift.io/smoke-entry": e.pair.Route + "/" + e.pair.Model,
				"e2e.lightspeed.openshift.io/scenario":    e.scenario.Name,
			},
		},
		Spec: agenticv1alpha1.AgenticRunSpec{
			Request: e.scenario.Spec.Request,
			Tools:   tools,
			// Execution and verification are declared but never approved, so
			// the run stops at Proposed.
			Analysis: step, Execution: step, Verification: step,
		},
	}
}

// analysisDone reports whether the analysis finished in a passing phase:
// Proposed (waiting for execution approval), or Completed because the
// analysis found nothing to do. Smoke checks that the service runs with the
// model, not the quality of its analysis, so "no action required" passes and
// is noted in the summary.
func analysisDone(conditions []metav1.Condition) (bool, string) {
	analyzed := meta.FindStatusCondition(conditions, agenticv1alpha1.AgenticRunConditionAnalyzed)
	if analyzed == nil || analyzed.Status != metav1.ConditionTrue {
		return false, ""
	}
	switch agenticv1alpha1.DerivePhase(conditions) {
	case agenticv1alpha1.AgenticRunPhaseProposed:
		return true, ""
	case agenticv1alpha1.AgenticRunPhaseCompleted:
		if analyzed.Reason == agenticv1alpha1.ReasonNoActionRequired {
			return true, "no action required"
		}
	}
	return false, ""
}

// waitForAnalysis polls until the run is Proposed, reaches another terminal
// phase, or ctx expires. observeErr is set when the run could never be read,
// which is reported as a product failure rather than a timeout.
func (e smokeEntry) waitForAnalysis(ctx context.Context, name string) (run agenticv1alpha1.AgenticRun, timedOut bool, observeErr error) {
	observed := false
	var lastErr error
	err := wait.PollUntilContextCancel(ctx, pollInterval, true, func(ctx context.Context) (bool, error) {
		if err := e.c.Get(ctx, types.NamespacedName{Name: name, Namespace: testNS}, &run); err != nil {
			lastErr = err
			return false, nil
		}
		observed = true
		phase := agenticv1alpha1.DerivePhase(run.Status.Conditions)
		return phase == agenticv1alpha1.AgenticRunPhaseProposed || terminalPhases[phase], nil
	})
	if !observed && lastErr != nil {
		return run, false, lastErr
	}
	return run, err != nil, nil
}

func (e smokeEntry) ownedAnalysisResult(ctx context.Context, uid types.UID) error {
	var list agenticv1alpha1.AnalysisResultList
	if err := e.c.List(ctx, &list, client.InNamespace(testNS), client.MatchingLabels{runLabel: string(uid)}); err != nil {
		return fmt.Errorf("list AnalysisResult: %w", err)
	}
	for _, r := range list.Items {
		for _, ref := range r.OwnerReferences {
			if ref.UID == uid {
				return nil
			}
		}
	}
	return fmt.Errorf("no AnalysisResult owned by the run (found %d)", len(list.Items))
}

// collectDiagnostics archives the entry's run, Result CRs, sandbox Pods,
// logs, events and OTEL records before deletion, and returns the sandbox
// termination messages, logs and OTEL records as classification evidence.
// Collection is best-effort: failures are logged, not fatal. Secrets are
// never read.
func (e smokeEntry) collectDiagnostics(t *testing.T, run *agenticv1alpha1.AgenticRun) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	labels := client.MatchingLabels{runLabel: string(run.UID)}
	inNS := client.InNamespace(testNS)

	archive := func(name string, err error, obj any) {
		if err != nil {
			t.Logf("diagnostics: %s: %v", name, err)
			return
		}
		e.writeYAML(t, name, obj)
	}
	var current agenticv1alpha1.AgenticRun
	archive("agenticrun.yaml", e.c.Get(ctx, client.ObjectKeyFromObject(run), &current), &current)
	var analysis agenticv1alpha1.AnalysisResultList
	archive("analysisresults.yaml", e.c.List(ctx, &analysis, inNS, labels), &analysis)
	var execution agenticv1alpha1.ExecutionResultList
	archive("executionresults.yaml", e.c.List(ctx, &execution, inNS, labels), &execution)
	var verification agenticv1alpha1.VerificationResultList
	archive("verificationresults.yaml", e.c.List(ctx, &verification, inNS, labels), &verification)

	var evidence []string
	involved := map[string]bool{run.Name: true}
	var pods corev1.PodList
	if err := e.c.List(ctx, &pods, inNS, labels); err != nil {
		t.Logf("diagnostics: list sandbox pods: %v", err)
	}
	e.writeYAML(t, "pods.yaml", &pods)
	for _, pod := range pods.Items {
		involved[pod.Name] = true
		for _, status := range append(pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses...) {
			if term := status.State.Terminated; term != nil {
				evidence = append(evidence, term.Reason, term.Message)
			}
		}
		logs := podLogs(ctx, e.clientset, pod)
		evidence = append(evidence, logs)
		e.writeFile(t, "sandbox-"+pod.Name+".log", []byte(logs))
	}

	var events corev1.EventList
	if err := e.c.List(ctx, &events, inNS); err != nil {
		t.Logf("diagnostics: list events: %v", err)
	} else {
		kept := events.Items[:0]
		for _, ev := range events.Items {
			if involved[ev.InvolvedObject.Name] {
				kept = append(kept, ev)
			}
		}
		events.Items = kept
		e.writeYAML(t, "events.yaml", &events)
	}

	archiveRunTemplogs(t, run, e.artifactDir)
	if e.artifactDir != "" {
		data, err := os.ReadFile(filepath.Join(e.artifactDir, "otel-sandbox.json"))
		switch {
		case err == nil:
			evidence = append(evidence, string(data))
		case !errors.Is(err, os.ErrNotExist):
			t.Logf("diagnostics: read otel-sandbox.json: %v", err)
		}
	}
	return evidence
}

func podLogs(ctx context.Context, clientset kubernetes.Interface, pod corev1.Pod) string {
	var b strings.Builder
	for _, container := range append(pod.Spec.InitContainers, pod.Spec.Containers...) {
		logCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		data, err := clientset.CoreV1().Pods(pod.Namespace).GetLogs(pod.Name, &corev1.PodLogOptions{Container: container.Name}).DoRaw(logCtx)
		cancel()
		fmt.Fprintf(&b, "==> %s <==\n", container.Name)
		if err != nil {
			fmt.Fprintf(&b, "log unavailable: %v\n", err)
			continue
		}
		b.Write(data)
		b.WriteString("\n")
	}
	return b.String()
}

// waitForSandboxRemoval logs, without failing, sandbox Pods that outlive
// their run so leaked preserved sandboxes show up in the output.
func (e smokeEntry) waitForSandboxRemoval(t *testing.T, run *agenticv1alpha1.AgenticRun) {
	if run.UID == "" {
		return
	}
	var pods corev1.PodList
	var listErr error
	listed := false
	err := wait.PollUntilContextTimeout(context.Background(), 2*time.Second, time.Minute, true, func(ctx context.Context) (bool, error) {
		if listErr = e.c.List(ctx, &pods, client.InNamespace(testNS), client.MatchingLabels{runLabel: string(run.UID)}); listErr != nil {
			return false, nil
		}
		listed = true
		return len(pods.Items) == 0, nil
	})
	switch {
	case err == nil:
	case !listed || listErr != nil:
		t.Logf("WARNING: could not verify sandbox removal for %s: %v", run.Name, listErr)
	default:
		t.Logf("WARNING: %d sandbox pod(s) for %s remain after deletion", len(pods.Items), run.Name)
	}
}

func conditionText(conditions []metav1.Condition) []string {
	var text []string
	for _, c := range conditions {
		text = append(text, c.Type+" "+string(c.Status)+" "+c.Reason+": "+c.Message)
	}
	return text
}

// failureMessage returns the first False workflow condition's message.
func failureMessage(conditions []metav1.Condition) string {
	for _, c := range conditions {
		if c.Status == metav1.ConditionFalse && c.Message != "" {
			return c.Reason + ": " + c.Message
		}
	}
	return ""
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

func (e smokeEntry) writeYAML(t *testing.T, name string, obj any) {
	data, err := sigsyaml.Marshal(obj)
	if err != nil {
		t.Logf("marshal %s: %v", name, err)
		return
	}
	e.writeFile(t, name, data)
}

func (e smokeEntry) writeJSON(t *testing.T, name string, v any) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Logf("marshal %s: %v", name, err)
		return
	}
	e.writeFile(t, name, data)
}

func (e smokeEntry) writeFile(t *testing.T, name string, data []byte) {
	if e.artifactDir == "" {
		return
	}
	if err := os.MkdirAll(e.artifactDir, 0o755); err != nil {
		t.Logf("create %s: %v", e.artifactDir, err)
		return
	}
	if err := os.WriteFile(filepath.Join(e.artifactDir, name), data, 0o644); err != nil {
		t.Logf("write %s: %v", name, err)
	}
}

// writeSmokeSummary writes smoke-summary.json and smoke-summary.md, and logs
// the Markdown table. History problems only warn (they never fail the job).
func writeSmokeSummary(t *testing.T, versions []byte, historyPath string, routes []string, results []models.Run) {
	now := time.Now().UTC()
	summary := models.Summary{
		GeneratedAt:    now.Format(time.RFC3339),
		OperatorCommit: os.Getenv("E2E_OPERATOR_COMMIT"),
		ModelVersions:  string(versions),
		RouteFilter:    routes,
		Results:        results,
	}
	if summary.Results == nil {
		summary.Results = []models.Run{}
	}
	if data, err := os.ReadFile(historyPath); err != nil {
		t.Logf("WARNING: cannot read model history: %v", err)
	} else if records, err := models.ParseHistory(data); err != nil {
		t.Logf("WARNING: invalid model history: %v", err)
	} else {
		summary.Swapped = models.SwappedRows(records, now.Format(time.DateOnly))
	}
	md := summary.Markdown()
	t.Log("\n" + md)
	base := os.Getenv("ARTIFACT_DIR")
	if base == "" {
		return
	}
	data, err := json.MarshalIndent(summary, "", "  ")
	if err != nil {
		t.Errorf("marshal smoke summary: %v", err)
		return
	}
	if err := os.MkdirAll(base, 0o755); err != nil {
		t.Errorf("create %s: %v", base, err)
		return
	}
	for name, content := range map[string][]byte{"smoke-summary.json": data, "smoke-summary.md": []byte(md)} {
		if err := os.WriteFile(filepath.Join(base, name), content, 0o644); err != nil {
			t.Errorf("write %s: %v", name, err)
		}
	}
}
