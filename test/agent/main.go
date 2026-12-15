// Mock agent for e2e and local testing (batch mode).
//
// Contract: the operator mounts an input ConfigMap at /input/ with four keys:
//
//	query          — the user's request text
//	output-schema  — JSON schema identifying the step (analysis/execution/verification/escalation)
//	context        — JSON with targetNamespaces, approvedOption, etc.
//	result-template — JSON for the Result CR (apiVersion, kind, metadata, spec); sandbox fills status
//
// The mock reads /input/, creates the Result CR via the Kubernetes API, patches
// its status subresource with a canned response + Completed=True condition,
// and exits 0. For execution/verification steps it sleeps first so e2e tests
// can observe in-flight RBAC.
//
// Build:  make -C test/agent docker-build
// Image:  quay.io/openshift-lightspeed/ols-qe:lightspeed-mock-agent2
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"strings"
	"syscall"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agenticv1alpha1 "github.com/openshift/lightspeed-agentic-operator/api/v1alpha1"
	agenticrun "github.com/openshift/lightspeed-agentic-operator/controller/agenticrun"
)

const inputDir = "/input"

// Mock behavior keywords — embed in the AgenticRun request text to
// trigger failure modes in e2e tests.
const (
	MockTimeout   = "MOCK_TIMEOUT"    // sleep forever, never create Result CR → SandboxTimeout
	MockCrash     = "MOCK_CRASH"      // exit 1 immediately, no Result CR → SandboxFailed
	MockNoStatus  = "MOCK_NO_STATUS"  // create Result CR but don't patch status, exit 0 → SandboxFailed (partial write)
	MockAgentFail = "MOCK_AGENT_FAIL" // exit 0, Result CR with failureReason + Completed=True → AgentFailed
	// MockVerifyFail makes ONLY the verification step report an objective
	// failure (VerificationResult Completed reason=Failed with a failing check);
	// analysis and execution still succeed. Drives the escalate-on-verification-
	// failure path (OLS-3817): Verified=False → Escalating.
	//
	// Propagation: the operator only embeds the request text in the ANALYSIS
	// query (buildAnalysisQuery); the verification query is built from the
	// approved option + execution result (buildVerificationQuery), NOT the
	// request. So the keyword cannot reach the verification step directly. The
	// analysis mock therefore stamps this marker into the RemediationOption it
	// emits; the operator serializes that option into the verification query
	// (OptionJSON), which is how the verification step sees it. See
	// setStatus/AnalysisResult below.
	MockVerifyFail = "MOCK_VERIFY_FAIL"
	// MockOmitPeak makes every step report its usage WITHOUT peakInputTokens.
	// Drives the operator's incomplete-reporting advisory path: the Result CR
	// must be accepted with the field absent, a Warning is attached to it, and
	// the AgenticRun records tokenUsageReported=False/Incomplete while still
	// completing normally.
	MockOmitPeak = "MOCK_OMIT_PEAK"
	// MockOmitOptional makes every step report its usage WITHOUT reasoningTokens
	// and toolTokens. Optional fields are silent when absent: no Warning, no
	// change to the TokenUsageReported condition (only the counter moves).
	MockOmitOptional = "MOCK_OMIT_OPTIONAL"
)

// mockFlags carries the behavior switches extracted from the request text.
type mockFlags struct {
	verifyFail   bool
	omitPeak     bool
	omitOptional bool
}

// parseMockFlags reads every behavior keyword out of the request text. The
// request reaches the analysis step only; downstream steps see whatever the
// analysis Result CR propagates into the option summary.
func parseMockFlags(query string) mockFlags {
	return mockFlags{
		verifyFail:   strings.Contains(query, MockVerifyFail),
		omitPeak:     strings.Contains(query, MockOmitPeak),
		omitOptional: strings.Contains(query, MockOmitOptional),
	}
}

// optionMarkers returns the behavior keywords the verification step must see.
// The request text only reaches the analysis query, so the markers ride inside
// the RemediationOption summary, which the operator serializes into the
// verification query. See buildVerificationQuery.
func (f mockFlags) optionMarkers() []string {
	var markers []string
	if f.verifyFail {
		markers = append(markers, MockVerifyFail)
	}
	if f.omitPeak {
		markers = append(markers, MockOmitPeak)
	}
	if f.omitOptional {
		markers = append(markers, MockOmitOptional)
	}
	return markers
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	log.Println("mock agent starting (batch mode)")

	query := mustReadFile(inputDir + "/query")
	schemaRaw := mustReadFile(inputDir + "/output-schema")
	ctxRaw := mustReadFile(inputDir + "/context")
	tmplRaw := mustReadFile(inputDir + "/result-template")

	step := stepFromSchema(schemaRaw)
	targetNS := pickNamespace(ctxRaw)
	queryStr := string(query)
	flags := parseMockFlags(queryStr)
	// Build stamp: if this line is absent from a sandbox pod's logs, the cluster
	// is running a STALE mock image and the fix under test never ran. See OLS-3817.
	log.Printf("mock-agent build=OLS-3817-verifyfail-via-option+OLS-5150-transient-retry step=%s target_ns=%s query_len=%d verify_fail=%v omit_peak=%v",
		step, targetNS, len(query), flags.verifyFail, flags.omitPeak)

	// Failure modes triggered by keywords in the query text.
	switch {
	case strings.Contains(queryStr, MockTimeout):
		log.Println("MOCK_TIMEOUT: sleeping forever")
		time.Sleep(24 * time.Hour)
	case strings.Contains(queryStr, MockCrash):
		log.Fatalf("MOCK_CRASH: exiting without creating Result CR")
	case strings.Contains(queryStr, MockAgentFail):
		log.Println("MOCK_AGENT_FAIL: exiting 0 without creating Result CR")
		return
	}

	if d := stepDelay(step); d > 0 {
		log.Printf("delaying %s for step=%s", d, step)
		time.Sleep(d)
	}

	c := mustNewClient()
	ctx := context.Background()
	cr := newResultCR(step, tmplRaw)
	// OLS-5150: retry transient pod→API-server network blips (TLS handshake
	// timeouts, connection resets, EOF) so they don't fail the e2e step.
	cr, createErr := createResultCR(ctx, c, cr)
	if createErr != nil {
		kind := cr.GetObjectKind().GroupVersionKind().Kind
		log.Fatalf("create %s %s/%s: %v", kind, cr.GetNamespace(), cr.GetName(), createErr)
	}
	log.Printf("created %s %s/%s", cr.GetObjectKind().GroupVersionKind().Kind, cr.GetNamespace(), cr.GetName())

	if strings.Contains(queryStr, MockNoStatus) {
		log.Println("MOCK_NO_STATUS: CR created without status patch — exiting 0")
		return
	}

	if err := updateResultStatus(ctx, c, cr, func(o client.Object) { setStatus(o, targetNS, flags) }); err != nil {
		log.Fatalf("update status: %v", err)
	}
	log.Printf("status updated, step=%s — exiting 0", step)
}

// ---------------------------------------------------------------------------
// Input helpers
// ---------------------------------------------------------------------------

func mustReadFile(path string) []byte {
	data, err := os.ReadFile(path)
	if err != nil {
		log.Fatalf("read %s: %v", path, err)
	}
	return data
}

func stepFromSchema(raw []byte) string {
	compact := compactJSON(raw)
	switch {
	case bytes.Equal(compact, compactJSON(agenticrun.ExecutionOutputSchema)):
		return "execution"
	case bytes.Equal(compact, compactJSON(agenticrun.VerificationOutputSchema)):
		return "verification"
	case bytes.Equal(compact, compactJSON(agenticrun.EscalationOutputSchema)):
		return "escalation"
	default:
		return "analysis"
	}
}

func compactJSON(raw json.RawMessage) []byte {
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return raw
	}
	return buf.Bytes()
}

func stepDelay(step string) time.Duration {
	switch step {
	case "execution", "verification":
		return 60 * time.Second
	default:
		return 0
	}
}

func pickNamespace(ctxRaw []byte) string {
	var c struct {
		TargetNamespaces []string `json:"targetNamespaces"`
	}
	if err := json.Unmarshal(ctxRaw, &c); err == nil && len(c.TargetNamespaces) > 0 && c.TargetNamespaces[0] != "" {
		return c.TargetNamespaces[0]
	}
	return "default"
}

// ---------------------------------------------------------------------------
// Kubernetes client
// ---------------------------------------------------------------------------

func mustNewClient() client.Client {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		log.Printf("not in cluster (%v), falling back to kubeconfig", err)
		loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
		cfg, err = clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loadingRules, nil).ClientConfig()
		if err != nil {
			log.Fatalf("kubeconfig: %v", err)
		}
	}

	s := scheme.Scheme
	utilruntime.Must(agenticv1alpha1.AddToScheme(s))

	c, err := client.New(cfg, client.Options{Scheme: s})
	if err != nil {
		log.Fatalf("create client: %v", err)
	}
	return c
}

// ---------------------------------------------------------------------------
// Transient-network retry (OLS-5150)
// ---------------------------------------------------------------------------

const retryAttempts = 4

var (
	// retryBackoff is the base backoff (2s, 4s, 8s across retries); a var so
	// tests can shorten it.
	retryBackoff = 2 * time.Second
	// requestTimeout bounds each individual API request so a stalled
	// connection returns control to the retry loop; it is independent of the
	// retry budget. Also a var for tests.
	requestTimeout = 30 * time.Second
)

// isTransient reports whether err is a network-level failure worth retrying:
// timeouts (including net/http's TLS handshake timeout), connection
// reset/refused/unreachable, and unexpected EOF. Definitive API rejections
// (Forbidden, AlreadyExists, Invalid, ...) are not transient.
func isTransient(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.EHOSTUNREACH) ||
		errors.Is(err, syscall.ENETUNREACH) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return netErr.Timeout() || netErr.Temporary()
	}
	return false
}

// retryOnError runs op, retrying errors for which retryable returns true with
// exponential backoff until op succeeds, returns a non-retryable error, or
// attempts are exhausted.
func retryOnError(ctx context.Context, what string, retryable func(error) bool, op func() error) error {
	var err error
	for attempt := 1; attempt <= retryAttempts; attempt++ {
		if err = op(); err == nil {
			if attempt > 1 {
				log.Printf("%s: succeeded on attempt %d/%d", what, attempt, retryAttempts)
			}
			return nil
		}
		if !retryable(err) || attempt == retryAttempts {
			return err
		}
		backoff := retryBackoff << (attempt - 1)
		log.Printf("%s: transient API error (attempt %d/%d), retrying in %s: %v", what, attempt, retryAttempts, backoff, err)
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return err
}

// createResultCR creates cr, retrying transient network errors. When the CR
// already exists it is adopted only if it belongs to this run (controller
// owner UID match) — a previous attempt whose response was lost in a network
// blip — so a name collision with another run still fails fast, as an
// un-retried create would. The returned object (cr, or the adopted copy)
// carries the server's resourceVersion and is ready for the status update.
func createResultCR(ctx context.Context, c client.Client, cr client.Object) (client.Object, error) {
	kind := cr.GetObjectKind().GroupVersionKind().Kind
	obj := cr
	err := retryOnError(ctx, "create "+kind, isTransient, func() error {
		rctx, cancel := context.WithTimeout(ctx, requestTimeout)
		defer cancel()
		if err := c.Create(rctx, cr); err != nil {
			if !apierrors.IsAlreadyExists(err) {
				return err
			}
			existing := cr.DeepCopyObject().(client.Object)
			gctx, gcancel := context.WithTimeout(ctx, requestTimeout)
			defer gcancel()
			if getErr := c.Get(gctx, client.ObjectKeyFromObject(cr), existing); getErr != nil {
				return getErr
			}
			if controllerOwnerUID(existing) != controllerOwnerUID(cr) {
				// Another run's Result with the same (63-char-truncated) name.
				return err
			}
			log.Printf("create %s %s/%s: already exists with matching owner — adopting", kind, cr.GetNamespace(), cr.GetName())
			obj = existing
		}
		return nil
	})
	return obj, err
}

// updateResultStatus applies the intended status via applyStatus and updates
// the status subresource, retrying transient network errors. A Conflict means
// the previous write may have committed but its response was lost mid-blip:
// the object is refetched from the server, and the retry loop replays the
// update with the status re-applied on the fresh object.
func updateResultStatus(ctx context.Context, c client.Client, cr client.Object, applyStatus func(client.Object)) error {
	obj := cr
	retryable := func(err error) bool { return isTransient(err) || apierrors.IsConflict(err) }
	return retryOnError(ctx, "update status", retryable, func() error {
		applyStatus(obj)
		rctx, cancel := context.WithTimeout(ctx, requestTimeout)
		defer cancel()
		err := c.Status().Update(rctx, obj)
		if apierrors.IsConflict(err) {
			log.Printf("update status: conflict — refreshing object and replaying")
			fresh := cr.DeepCopyObject().(client.Object)
			gctx, gcancel := context.WithTimeout(ctx, requestTimeout)
			defer gcancel()
			if getErr := c.Get(gctx, client.ObjectKeyFromObject(cr), fresh); getErr != nil {
				return getErr
			}
			obj = fresh
			return err // retryable: the next attempt replays on the fresh object
		}
		return err
	})
}

// controllerOwnerUID returns the UID of the object's controlling owner, if any.
func controllerOwnerUID(obj client.Object) types.UID {
	for _, ref := range obj.GetOwnerReferences() {
		if ref.Controller != nil && *ref.Controller {
			return ref.UID
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// Result CR: create from template, then fill status
// ---------------------------------------------------------------------------

func newResultCR(step string, tmplRaw []byte) client.Object {
	switch step {
	case "execution":
		var cr agenticv1alpha1.ExecutionResult
		must(json.Unmarshal(tmplRaw, &cr))
		return &cr
	case "verification":
		var cr agenticv1alpha1.VerificationResult
		must(json.Unmarshal(tmplRaw, &cr))
		return &cr
	case "escalation":
		var cr agenticv1alpha1.EscalationResult
		must(json.Unmarshal(tmplRaw, &cr))
		return &cr
	default:
		var cr agenticv1alpha1.AnalysisResult
		must(json.Unmarshal(tmplRaw, &cr))
		return &cr
	}
}

// mockTokenUsage returns deterministic values for the operator E2E tests.
// These values model non-zero usage from a sandbox without depending on an LLM.
// The optional fields exercise the complete-or-unset sum (reasoning, tool)
// and the maximum (peakInput) aggregation on the AgenticRun. peakInput is
// reported on every step because the operator treats its absence as a defect.
func mockTokenUsage(step string, flags mockFlags) agenticv1alpha1.TokenUsage {
	var input, output, reasoning, tool, peak int64
	model := "mock-model"
	switch step {
	case "analysis":
		input, output = 100, 200
		reasoning, tool, peak = 20, 30, 100
	case "execution":
		input, output = 110, 210
		reasoning, tool, peak = 21, 31, 110
	case "verification":
		input, output = 120, 220
		reasoning, tool, peak = 22, 32, 120
	case "escalation":
		input, output = 130, 230
		reasoning, tool, peak = 23, 33, 130
	}
	usage := agenticv1alpha1.TokenUsage{
		InputTokens:     &input,
		OutputTokens:    &output,
		ReasoningTokens: &reasoning,
		ToolTokens:      &tool,
		PeakInputTokens: &peak,
		Model:           model,
	}
	// Omit (never zero) the fields, so the operator sees "not reported" rather
	// than "reported as nothing".
	if flags.omitPeak {
		usage.PeakInputTokens = nil
	}
	if flags.omitOptional {
		usage.ReasoningTokens = nil
		usage.ToolTokens = nil
	}
	return usage
}

// setStatus fills a Result CR with the canned outcome for its workflow step.
func setStatus(obj client.Object, targetNS string, flags mockFlags) {
	now := metav1.Now()
	completed := []metav1.Condition{{
		Type:               "Completed",
		Status:             metav1.ConditionTrue,
		Reason:             "Succeeded",
		LastTransitionTime: now,
	}}

	switch cr := obj.(type) {
	case *agenticv1alpha1.AnalysisResult:
		cr.Status.TokenUsage = mockTokenUsage("analysis", flags)
		cr.Status.Conditions = completed
		cr.Status.ActionRequired = agenticv1alpha1.ActionRequiredTrue
		cr.Status.Diagnosis = agenticv1alpha1.DiagnosisResult{
			Summary:   "mock diagnosis",
			RootCause: "mock root cause",
		}
		// Stamp the behavior markers into the option summary so they survive
		// into the verification query (OptionJSON) — the request text itself
		// never reaches that step.
		optionSummary := "mock option summary"
		if markers := flags.optionMarkers(); len(markers) > 0 {
			optionSummary += " " + strings.Join(markers, " ")
		}
		cr.Status.Options = []agenticv1alpha1.RemediationOption{{
			Title:   "mock-remediation",
			Summary: optionSummary,
			Diagnosis: agenticv1alpha1.DiagnosisResult{
				Summary:   "mock diagnosis",
				RootCause: "mock root cause",
			},
			RemediationPlan: agenticv1alpha1.RemediationPlan{
				Description: "mock proposal description",
				Actions: []agenticv1alpha1.ProposedAction{
					{Command: fmt.Sprintf("kubectl get configmap -n %s", targetNS), Type: "pre-check", Description: "Check current configmap state"},
					{Command: fmt.Sprintf("kubectl patch configmap mock-cm -n %s -p '{\"data\":{\"key\":\"value\"}}'", targetNS), Type: "mutation", Description: "Patch configmap with fix"},
					{Command: fmt.Sprintf("kubectl get configmap mock-cm -n %s -o jsonpath='{.data.key}'", targetNS), Type: "post-check", Description: "Verify configmap was patched"},
				},
				Reversible: agenticv1alpha1.ReversibilityReversible,
			},
			Verification: agenticv1alpha1.VerificationPlan{
				Description: "mock verification plan",
				Steps: []agenticv1alpha1.VerificationStep{
					{Name: "mock-step", Command: "true", Expected: "ok", Type: "command"},
				},
			},
			RBAC: agenticv1alpha1.RBACResult{
				NamespaceScoped: []agenticv1alpha1.RBACRule{{
					Namespace:     targetNS,
					APIGroups:     []string{""},
					Resources:     []string{"configmaps"},
					Verbs:         []string{"get", "list", "patch"},
					Justification: "Read and patch configmaps for mock remediation",
				}},
			},
		}}

	case *agenticv1alpha1.ExecutionResult:
		cr.Status.TokenUsage = mockTokenUsage("execution", flags)
		cr.Status.Conditions = completed
		cr.Status.ActionsTaken = []agenticv1alpha1.ExecutionAction{{
			Type:        "mock",
			Description: "mock execution action",
			Outcome:     "Succeeded",
		}}

	case *agenticv1alpha1.VerificationResult:
		cr.Status.TokenUsage = mockTokenUsage("verification", flags)
		if flags.verifyFail {
			// Objective verification failure (OLS-3817): the agent ran and
			// reports the remediation did not work. Signal it via the
			// Completed condition reason=Failed so the operator escalates.
			cr.Status.Conditions = []metav1.Condition{{
				Type:               "Completed",
				Status:             metav1.ConditionTrue,
				Reason:             agenticv1alpha1.ResultReasonFailed,
				LastTransitionTime: now,
			}}
			cr.Status.Checks = []agenticv1alpha1.VerifyCheck{{
				Name:   "mock-check",
				Source: "mock",
				Value:  "not-ok",
				Result: "Failed",
			}}
			cr.Status.Summary = "mock verification failure (MOCK_VERIFY_FAIL)"
			break
		}
		cr.Status.Conditions = completed
		cr.Status.Checks = []agenticv1alpha1.VerifyCheck{{
			Name:   "mock-check",
			Source: "mock",
			Value:  "ok",
			Result: "Passed",
		}}
		cr.Status.Summary = "mock verification summary"

	case *agenticv1alpha1.EscalationResult:
		cr.Status.TokenUsage = mockTokenUsage("escalation", flags)
		cr.Status.Conditions = completed
		cr.Status.Summary = "mock escalation summary"
		cr.Status.Content = "mock escalation content"
	}
}

func must(err error) {
	if err != nil {
		log.Fatal(err)
	}
}
