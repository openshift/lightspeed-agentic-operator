//go:build product_e2e

package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agenticv1alpha1 "github.com/openshift/lightspeed-agentic-operator/api/v1alpha1"
	"github.com/openshift/lightspeed-agentic-operator/test/models"
)

func writeScenario(t *testing.T, root, name string, tags ...string) {
	t.Helper()
	dir := filepath.Join(root, "evals", "scenarios", name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	evals := "- conversation_group_id: " + name + "\n  tag: [" + strings.Join(tags, ", ") + "]\n  turns:\n    - openshift_agentic_run_spec:\n        request: Investigate " + name + "\n"
	for file, data := range map[string]string{"evals-ols-agentic.yaml": evals, "setup.sh": "#!/bin/bash\n"} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSmokeScenarioDiscovery(t *testing.T) {
	t.Setenv("E2E_SCENARIO_TAGS", "smoke")
	t.Setenv("E2E_SKIP_SCENARIOS", "")
	t.Setenv("E2E_PROVIDER", "")

	root := t.TempDir()
	writeScenario(t, root, "crashlooping_pod_alert", "core", "alert", "smoke")
	writeScenario(t, root, "pending_pvc_alert", "core", "alert")
	sc, err := singleScenario(discoverScenarios(t, root))
	if err != nil || sc.Name != "crashlooping_pod_alert" || sc.Spec.Request != "Investigate crashlooping_pod_alert" {
		t.Fatalf("single smoke scenario: %+v, %v", sc, err)
	}

	writeScenario(t, root, "pending_pvc_alert", "core", "alert", "smoke")
	if _, err := singleScenario(discoverScenarios(t, root)); err == nil || !strings.Contains(err.Error(), "matched 2") {
		t.Fatalf("two smoke scenarios accepted: %v", err)
	}
}

func TestSmokeCredentials(t *testing.T) {
	dir := t.TempDir()
	key := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	full := map[string]string{
		"VERTEX_PROVIDER_KEY_PATH":      key("vertex.json", `{"type":"service_account"}`),
		"VERTEX_PROJECT_ID":             "project",
		"OPENAI_PROVIDER_KEY_PATH":      key("openai", "sk-openai\n"),
		"AZUREOPENAI_PROVIDER_KEY_PATH": key("azure", "azure-key"),
		"AZURE_OPENAI_ENDPOINT":         "https://example.openai.azure.com/",
		"ANTHROPIC_PROVIDER_KEY_PATH":   key("anthropic", "sk-ant"),
		"BEDROCK_AWS_ACCESS_KEY_ID":     "AKIA",
		"BEDROCK_AWS_SECRET_ACCESS_KEY": "secret",
	}
	matrix := []models.Pair{
		{Route: "claude", Model: "a"}, {Route: "gemini", Model: "b"}, {Route: "openai", Model: "c"},
		{Route: "azure-openai", Model: "d"}, {Route: "anthropic", Model: "e"},
		{Route: "bedrock-claude", Model: "f"}, {Route: "bedrock-openai", Model: "openai.g"}, {Route: "openai", Model: "h"},
	}
	env := func(overrides map[string]string) func(string) string {
		return func(name string) string {
			if v, ok := overrides[name]; ok {
				return v
			}
			return full[name]
		}
	}

	creds, err := smokeCredentials(matrix, env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if len(creds) != 7 || string(creds["openai"].Key) != "sk-openai\n" || creds["bedrock-openai"].BedrockSecretKey != "secret" {
		t.Fatalf("unexpected credentials: %v", creds)
	}

	for _, tc := range []struct {
		name      string
		overrides map[string]string
		want      []string
	}{
		{"one missing", map[string]string{"ANTHROPIC_PROVIDER_KEY_PATH": ""}, []string{"anthropic: ANTHROPIC_PROVIDER_KEY_PATH is not set"}},
		{"several missing", map[string]string{"VERTEX_PROJECT_ID": "", "BEDROCK_AWS_SECRET_ACCESS_KEY": ""}, []string{
			"bedrock-claude: BEDROCK_AWS_SECRET_ACCESS_KEY is not set", "bedrock-openai: BEDROCK_AWS_SECRET_ACCESS_KEY is not set",
			"claude: VERTEX_PROJECT_ID is not set", "gemini: VERTEX_PROJECT_ID is not set",
		}},
		{"unreadable file", map[string]string{"OPENAI_PROVIDER_KEY_PATH": filepath.Join(dir, "missing")}, []string{"openai: cannot read OPENAI_PROVIDER_KEY_PATH"}},
		{"empty file", map[string]string{"AZUREOPENAI_PROVIDER_KEY_PATH": key("empty", " \n")}, []string{"azure-openai: AZUREOPENAI_PROVIDER_KEY_PATH points to an empty file"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := smokeCredentials(matrix, env(tc.overrides))
			if err == nil {
				t.Fatal("missing credentials accepted")
			}
			lines := strings.Split(err.Error(), "\n")
			if len(lines) != len(tc.want) {
				t.Fatalf("got %d problems, want %d:\n%v", len(lines), len(tc.want), err)
			}
			for i, want := range tc.want {
				if !strings.HasPrefix(lines[i], want) {
					t.Errorf("problem %d = %q, want prefix %q", i, lines[i], want)
				}
			}
		})
	}

	if _, err := smokeCredentials([]models.Pair{{Route: "vllm", Model: "x"}}, env(nil)); err == nil {
		t.Fatal("unknown route accepted")
	}
}

func TestSmokeTimeout(t *testing.T) {
	if d, err := smokeTimeout(""); err != nil || d != 8*time.Minute {
		t.Fatalf("default: %v, %v", d, err)
	}
	if d, err := smokeTimeout("90s"); err != nil || d != 90*time.Second {
		t.Fatalf("override: %v, %v", d, err)
	}
	for _, bad := range []string{"soon", "0s", "-1m"} {
		if _, err := smokeTimeout(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestSmokeArtifactDir(t *testing.T) {
	for _, tc := range []struct{ base, model, want string }{
		{"/a", "global.anthropic.claude-haiku-5-5", "/a/smoke/claude/global.anthropic.claude-haiku-5-5"},
		{"/a", "google/gemma:4 31b", "/a/smoke/claude/google_gemma_4_31b"},
		{"/a", "..", "/a/smoke/claude/_"},
		{"", "x", ""},
	} {
		if got := smokeArtifactDir(tc.base, models.Pair{Route: "claude", Model: tc.model}); got != tc.want {
			t.Errorf("smokeArtifactDir(%q, %q) = %q, want %q", tc.base, tc.model, got, tc.want)
		}
	}
}

func TestSmokeRunIsAnalysisOnly(t *testing.T) {
	s := newFakeScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).Build()
	createSmokePolicy(t, c)
	var policy agenticv1alpha1.ApprovalPolicy
	if err := c.Get(context.Background(), clientKey("cluster"), &policy); err != nil {
		t.Fatal(err)
	}
	if len(policy.Spec.Stages) != 1 || policy.Spec.Stages[0].Name != agenticv1alpha1.SandboxStepAnalysis ||
		policy.Spec.Stages[0].Approval != agenticv1alpha1.ApprovalModeAutomatic {
		t.Fatalf("smoke policy must auto-approve analysis only: %+v", policy.Spec.Stages)
	}

	e := smokeEntry{index: 3, pair: models.Pair{Route: "openai", Model: "m"}, scenario: discoveredScenario{
		Name: "crashlooping_pod_alert",
		Spec: evalsProposalSpec{Request: "Alert", Tools: evalsToolsSpec{Skills: []evalsSkill{{Image: "img", Paths: []string{"/skills/a"}}}}},
	}}
	run := e.newRun()
	if run.Name != "e2e-smoke-3" || run.Annotations[preserveSandboxAnnotation] != "true" {
		t.Fatalf("unexpected run metadata: %+v", run.ObjectMeta)
	}
	if run.Spec.Request != "Alert" || len(run.Spec.Tools.Skills) != 1 || run.Spec.Tools.Skills[0].Paths[0] != "/skills/a" {
		t.Fatalf("scenario spec not used: %+v", run.Spec)
	}
	// Execution is declared so the run waits at Proposed instead of completing.
	if run.Spec.Analysis.Agent != smokeAgentName || run.Spec.Execution.Agent != smokeAgentName {
		t.Fatalf("unexpected steps: %+v", run.Spec)
	}
}

func TestBuildProviderSpec(t *testing.T) {
	settings := providerSettings{VertexProjectID: "p", AzureEndpoint: "https://azure", BedrockRegion: "us-east-1", BedrockURL: "https://mantle"}
	for _, tc := range []struct {
		route, model string
		creds        providerCredentials
		wantType     agenticv1alpha1.LLMProviderType
		wantKey      string
	}{
		{"claude", "claude-haiku-5-5", providerCredentials{Key: []byte("{}")}, agenticv1alpha1.LLMProviderGoogleCloudVertex, "GOOGLE_APPLICATION_CREDENTIALS"},
		{"gemini", "gemini-3.1-flash-lite", providerCredentials{Key: []byte("{}")}, agenticv1alpha1.LLMProviderGoogleCloudVertex, "GOOGLE_APPLICATION_CREDENTIALS"},
		{"openai", "gpt-6-luna", providerCredentials{Key: []byte("k\n")}, agenticv1alpha1.LLMProviderOpenAI, "OPENAI_API_KEY"},
		{"azure-openai", "gpt-6-luna", providerCredentials{Key: []byte("k\n")}, agenticv1alpha1.LLMProviderAzureOpenAI, "AZURE_OPENAI_API_KEY"},
		{"anthropic", "claude-haiku-5-5", providerCredentials{Key: []byte("k\n")}, agenticv1alpha1.LLMProviderAnthropic, "ANTHROPIC_API_KEY"},
		{"bedrock-openai", "openai.gpt-6-luna", providerCredentials{BedrockAccessKey: "a", BedrockSecretKey: "s"}, agenticv1alpha1.LLMProviderAWSBedrock, "AWS_SECRET_ACCESS_KEY"},
	} {
		t.Run(tc.route, func(t *testing.T) {
			spec, data, err := buildProviderSpec(tc.route, tc.model, "sec", tc.creds, settings)
			if err != nil {
				t.Fatal(err)
			}
			if spec.Type != tc.wantType || len(data[tc.wantKey]) == 0 {
				t.Fatalf("spec %s, data keys %v", spec.Type, data)
			}
			if tc.route != "claude" && tc.route != "gemini" && strings.ContainsAny(string(data[tc.wantKey]), "\n ") {
				t.Errorf("%s key not trimmed: %q", tc.wantKey, data[tc.wantKey])
			}
		})
	}
	if spec, _, _ := buildProviderSpec("gemini", "gemini-x", "s", providerCredentials{}, settings); spec.GoogleCloudVertex.ModelProvider != agenticv1alpha1.GoogleCloudVertexModelProviderGoogle {
		t.Error("gemini model must select the Google model provider")
	}
	for _, tc := range []struct{ route, model string }{{"bedrock-claude", "x"}, {"claude", "gpt"}, {"vllm", "x"}} {
		if _, _, err := buildProviderSpec(tc.route, tc.model, "s", providerCredentials{}, settings); err == nil {
			t.Errorf("%s/%s accepted", tc.route, tc.model)
		}
	}
}

func clientKey(name string) types.NamespacedName { return types.NamespacedName{Name: name} }

func TestSmokeRouteFilter(t *testing.T) {
	matrix := []models.Pair{{Route: "claude", Model: "a"}, {Route: "openai", Model: "b"}, {Route: "openai", Model: "c"}, {Route: "gemini", Model: "d"}}
	if got, err := filterMatrix(matrix, nil); err != nil || len(got) != 4 {
		t.Fatalf("no filter: %v, %v", got, err)
	}
	got, err := filterMatrix(matrix, []string{"openai"})
	if err != nil || len(got) != 2 || got[0].Model != "b" || got[1].Model != "c" {
		t.Fatalf("openai only: %v, %v", got, err)
	}
	if got, err := filterMatrix(matrix, []string{"gemini", "claude"}); err != nil || len(got) != 2 || got[0].Route != "claude" {
		t.Fatalf("matrix order not kept: %v, %v", got, err)
	}
	if _, err := filterMatrix(matrix, []string{"openai", "vllm", "anthropic"}); err == nil || !strings.Contains(err.Error(), "[anthropic vllm]") {
		t.Fatalf("unknown routes accepted: %v", err)
	}
	if _, err := filterMatrix(nil, nil); err == nil {
		t.Fatal("empty matrix accepted")
	}
}

// The entry's duration must reach the summary, not only result.json.
func TestSmokeEntryReportsDuration(t *testing.T) {
	s := newFakeScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			time.Sleep(1100 * time.Millisecond)
			return errors.New("admission denied")
		},
	}).Build()
	dir := t.TempDir()
	e := smokeEntry{
		pair:  models.Pair{Route: "openai", Model: "gpt-x"},
		creds: providerCredentials{Key: []byte("k")}, c: c, artifactDir: dir,
	}
	got := e.run(t)
	if got.Result != models.ResultFailed || got.FailureClass != models.FailureProduct || !strings.Contains(got.Reason, "admission denied") {
		t.Fatalf("unexpected result: %+v", got)
	}
	if got.DurationSeconds < 1 {
		t.Fatalf("duration not returned: %+v", got)
	}
	data, err := os.ReadFile(filepath.Join(dir, "result.json"))
	if err != nil {
		t.Fatal(err)
	}
	var written models.Run
	if err := json.Unmarshal(data, &written); err != nil || written.DurationSeconds != got.DurationSeconds {
		t.Fatalf("result.json duration %d differs from returned %d (%v)", written.DurationSeconds, got.DurationSeconds, err)
	}
}

// A run that can never be read is a product failure, not a timeout.
func TestSmokeEntryUnreadableRun(t *testing.T) {
	s := newFakeScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*agenticv1alpha1.AgenticRun); ok && key.Name == "e2e-smoke-0" {
				return errors.New("agenticruns is forbidden")
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}).Build()
	e := smokeEntry{
		pair: models.Pair{Route: "openai", Model: "gpt-x"}, creds: providerCredentials{Key: []byte("k")},
		c: c, timeout: 3 * time.Second,
	}
	got := e.run(t)
	if got.Result != models.ResultFailed || got.FailureClass != models.FailureProduct || !strings.Contains(got.Reason, "cannot read AgenticRun: agenticruns is forbidden") {
		t.Fatalf("unexpected result: %+v", got)
	}
}

func TestRunScenarioScript(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.sh")
	if err := runScenarioScript(t, missing, time.Second, true); err != nil {
		t.Fatalf("missing optional script: %v", err)
	}
	if err := runScenarioScript(t, missing, time.Second, false); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing required script accepted: %v", err)
	}
	failing := filepath.Join(dir, "fail.sh")
	if err := os.WriteFile(failing, []byte("exit 3\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := runScenarioScript(t, failing, 5*time.Second, true); err == nil {
		t.Fatal("failing script reported success")
	}
}

// A previous run's files in the entry directory must not leak into this one.
func TestSmokeEntryStartsWithFreshArtifacts(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "smoke", "openai", "gpt-x")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(dir, "otel-sandbox.json")
	if err := os.WriteFile(stale, []byte(`[{"body":"Error code: 401"}]`), 0o644); err != nil {
		t.Fatal(err)
	}
	s := newFakeScheme(t)
	e := smokeEntry{pair: models.Pair{Route: "vllm", Model: "gpt-x"}, c: fake.NewClientBuilder().WithScheme(s).Build(), artifactDir: dir}
	e.run(t)
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale artifact kept: %v", err)
	}
}

func TestArtifactDirFallsBackWhenResetFails(t *testing.T) {
	// A successful reset keeps the entry directory.
	if got, err := artifactDirForRun("smoke/openai/gpt-x", nil); err != nil || got != "smoke/openai/gpt-x" {
		t.Fatalf("successful reset changed the directory: %s, %v", got, err)
	}

	// A failed reset must not fail the entry and must not reuse the
	// directory: stale files (for example otel-sandbox.json) could otherwise
	// become evidence for this entry. The fallback is created exclusively,
	// so it is empty even when a same-named directory exists.
	busy := t.TempDir() // parent containing an old fallback with stale evidence
	staleDir := filepath.Join(busy, "gpt-x-run-old")
	if err := os.MkdirAll(staleDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staleDir, "otel-sandbox.json"), []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := artifactDirForRun(filepath.Join(busy, "gpt-x"), errors.New("permission denied"))
	if err != nil {
		t.Fatalf("fallback creation: %v", err)
	}
	if filepath.Dir(got) != busy || !strings.HasPrefix(filepath.Base(got), "gpt-x-run-") {
		t.Fatalf("fallback is not a run-stamped sibling: %s", got)
	}
	entries, err := os.ReadDir(got)
	if err != nil || len(entries) != 0 {
		t.Fatalf("fallback directory is not empty: %v, %d entries", err, len(entries))
	}

	// If even the fallback cannot be created, "" disables file artifacts
	// instead of risking stale evidence; the entry still runs.
	if got, err := artifactDirForRun(filepath.Join(busy, "nope", "gpt-x"), errors.New("permission denied")); err == nil || got != "" {
		t.Fatalf("double failure should disable file artifacts: %s, %v", got, err)
	}
}

func newFakeScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := agenticv1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestAnalysisDone(t *testing.T) {
	analyzed := func(status metav1.ConditionStatus, reason string) metav1.Condition {
		return metav1.Condition{Type: agenticv1alpha1.AgenticRunConditionAnalyzed, Status: status, Reason: reason}
	}
	for _, tc := range []struct {
		name       string
		conditions []metav1.Condition
		done       bool
		note       string
	}{
		{"proposed", []metav1.Condition{analyzed(metav1.ConditionTrue, "Succeeded")}, true, ""},
		{"no action required", []metav1.Condition{analyzed(metav1.ConditionTrue, agenticv1alpha1.ReasonNoActionRequired)}, true, "no action required"},
		{"analyzing", []metav1.Condition{analyzed(metav1.ConditionUnknown, "Running")}, false, ""},
		{"analysis failed", []metav1.Condition{analyzed(metav1.ConditionFalse, "SandboxFailed")}, false, ""},
		{"pending", nil, false, ""},
		{"executing", []metav1.Condition{analyzed(metav1.ConditionTrue, "Succeeded"), {Type: agenticv1alpha1.AgenticRunConditionExecuted, Status: metav1.ConditionUnknown}}, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if done, note := analysisDone(tc.conditions); done != tc.done || note != tc.note {
				t.Fatalf("analysisDone() = %v, %q; want %v, %q", done, note, tc.done, tc.note)
			}
		})
	}
}

// smokeOutcomeClient serves the entry's run with the given Analyzed condition
// and an AnalysisResult owned by it, after listDelay.
func smokeOutcomeClient(t *testing.T, analyzedReason string, listDelay time.Duration) client.Client {
	return fake.NewClientBuilder().WithScheme(newFakeScheme(t)).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if run, ok := obj.(*agenticv1alpha1.AgenticRun); ok {
				run.Status.Conditions = []metav1.Condition{{Type: agenticv1alpha1.AgenticRunConditionAnalyzed, Status: metav1.ConditionTrue, Reason: analyzedReason}}
			}
			return nil
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			results, ok := list.(*agenticv1alpha1.AnalysisResultList)
			if !ok {
				return c.List(ctx, list, opts...)
			}
			time.Sleep(listDelay)
			var run agenticv1alpha1.AgenticRun
			if err := c.Get(ctx, types.NamespacedName{Name: "e2e-smoke-0", Namespace: testNS}, &run); err != nil {
				return err
			}
			results.Items = []agenticv1alpha1.AnalysisResult{{ObjectMeta: metav1.ObjectMeta{
				Name: "result", OwnerReferences: []metav1.OwnerReference{{UID: run.UID}},
			}}}
			return nil
		},
	}).Build()
}

func TestSmokeEntryNoActionRequiredPasses(t *testing.T) {
	e := smokeEntry{
		pair: models.Pair{Route: "openai", Model: "gpt-x"}, creds: providerCredentials{Key: []byte("k")},
		c: smokeOutcomeClient(t, agenticv1alpha1.ReasonNoActionRequired, 0), timeout: 5 * time.Second,
	}
	got := e.run(t)
	if got.Result != models.ResultPassed || got.FailureClass != "" || got.Reason != "no action required" {
		t.Fatalf("unexpected result: %+v", got)
	}
}

// An AnalysisResult check that succeeds after the deadline is a timeout.
func TestSmokeEntryLateAnalysisResultIsTimeout(t *testing.T) {
	e := smokeEntry{
		pair: models.Pair{Route: "openai", Model: "gpt-x"}, creds: providerCredentials{Key: []byte("k")},
		c: smokeOutcomeClient(t, "Succeeded", 1500*time.Millisecond), timeout: time.Second,
	}
	got := e.run(t)
	if got.Result != models.ResultFailed || got.FailureClass != models.FailureTimeout {
		t.Fatalf("late success accepted: %+v", got)
	}
}

func TestUniqueArtifactDirs(t *testing.T) {
	ok := []models.Pair{{Route: "openai", Model: "gpt-x"}, {Route: "azure-openai", Model: "gpt-x"}, {Route: "openai", Model: "gpt-y"}}
	if err := uniqueArtifactDirs(ok); err != nil {
		t.Fatalf("distinct entries rejected: %v", err)
	}
	clash := []models.Pair{{Route: "openai", Model: "org/model"}, {Route: "openai", Model: "org:model"}}
	if err := uniqueArtifactDirs(clash); err == nil || !strings.Contains(err.Error(), `"org/model" and "org:model"`) {
		t.Fatalf("collision accepted: %v", err)
	}
}

// A Create that never returns is bounded by createTimeout.
func TestSmokeEntryCreateIsBounded(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(newFakeScheme(t)).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			deadline, ok := ctx.Deadline()
			if !ok {
				return errors.New("create without deadline")
			}
			if time.Until(deadline) > createTimeout {
				return errors.New("deadline longer than createTimeout")
			}
			return errors.New("stalled")
		},
	}).Build()
	e := smokeEntry{pair: models.Pair{Route: "openai", Model: "gpt-x"}, creds: providerCredentials{Key: []byte("k")}, c: c}
	if got := e.run(t); !strings.Contains(got.Reason, "stalled") {
		t.Fatalf("create ran without a deadline: %+v", got)
	}
}
