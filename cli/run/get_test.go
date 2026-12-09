package run

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"unicode/utf8"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/yaml"
	"testing"

	agenticv1alpha1 "github.com/openshift/lightspeed-agentic-operator/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// These tests catch missing expansion, incorrect namespace/order, and lost optional fields.
func TestGet_ResultDetails(t *testing.T) {
	streams, out, _ := fakeStreams()
	p := testAgenticRun("fix", "demo")
	p.Status.Steps.Analysis.Results = []agenticv1alpha1.StepResultRef{{Name: "missing"}, {Name: "a1"}, {Name: "a2"}}
	p.Status.Steps.Execution.Results = []agenticv1alpha1.StepResultRef{{Name: "e1"}, {Name: "e2"}}
	p.Status.Steps.Verification.Results = []agenticv1alpha1.StepResultRef{{Name: "v1"}}
	zero, input := int64(0), int64(123)
	reasoning, tool, peak := int64(11), int64(7), int64(321)
	fc := fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(p,
		&agenticv1alpha1.AnalysisResult{ObjectMeta: metav1.ObjectMeta{Name: "a1", Namespace: "demo"}, Status: agenticv1alpha1.AnalysisResultStatus{Diagnosis: agenticv1alpha1.DiagnosisResult{Summary: "initial diagnosis", RootCause: "initial cause"}}},
		&agenticv1alpha1.AnalysisResult{ObjectMeta: metav1.ObjectMeta{Name: "a2", Namespace: "demo"}, Status: agenticv1alpha1.AnalysisResultStatus{Options: []agenticv1alpha1.RemediationOption{{Title: "first option", Diagnosis: agenticv1alpha1.DiagnosisResult{Summary: "revised diagnosis", RootCause: "revised cause"}}, {Title: "minimal option"}}, FailureReason: "analysis failure detail"}},
		&agenticv1alpha1.ExecutionResult{ObjectMeta: metav1.ObjectMeta{Name: "e1", Namespace: "demo"}, Status: agenticv1alpha1.ExecutionResultStatus{ActionsTaken: []agenticv1alpha1.ExecutionAction{{Type: "patch", Description: "first action", Outcome: "Succeeded", Output: "patched deployment"}, {Type: "wait", Description: "second action", Outcome: "Failed", Error: "rollout timed out"}}, TokenUsage: agenticv1alpha1.TokenUsage{InputTokens: &input, OutputTokens: &zero, Model: "test-model"}, FailureReason: "execution failure detail"}},
		&agenticv1alpha1.ExecutionResult{ObjectMeta: metav1.ObjectMeta{Name: "e2", Namespace: "demo"}, Status: agenticv1alpha1.ExecutionResultStatus{ActionsTaken: []agenticv1alpha1.ExecutionAction{{Type: "check", Description: "third action", Outcome: "Succeeded"}}}},
		&agenticv1alpha1.VerificationResult{ObjectMeta: metav1.ObjectMeta{Name: "v1", Namespace: "demo"}, Status: agenticv1alpha1.VerificationResultStatus{Checks: []agenticv1alpha1.VerifyCheck{{Name: "availability", Source: "oc get deployment", Value: "ready", Result: "Passed"}, {Name: "alert", Source: "query alert", Value: "firing", Result: "Failed"}}, TokenUsage: agenticv1alpha1.TokenUsage{ReasoningTokens: &reasoning, ToolTokens: &tool, PeakInputTokens: &peak}, FailureReason: "verification failure detail"}},
	).Build()
	o := &GetOptions{client: fc, name: "fix", namespace: "demo", IOStreams: streams}
	if err := o.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	last := -1
	for _, want := range []string{"Details unavailable: result not found", "initial diagnosis", "initial cause", "first option", "revised diagnosis", "revised cause", "minimal option", "analysis failure detail", "patch", "first action", "patched deployment", "wait", "second action", "rollout timed out", "third action", "Check: availability (result=Passed)", "oc get deployment", "ready", "Check: alert (result=Failed)", "query alert", "firing"} {
		pos := strings.Index(text, want)
		if pos < 0 || pos <= last {
			t.Errorf("missing/out-of-order %q in:\n%s", want, text)
		}
		last = pos
	}
	for _, want := range []string{"Succeeded", "Failed", "input=123", "output=0", "test-model", "reasoning (included in output)=11", "tool (estimated input subset)=7", "peak-input (context occupancy)=321", "execution failure detail", "verification failure detail"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
	// The execution section (e1/e2) reports only input and output; the
	// verification section legitimately carries the other token labels.
	executionSection := strings.Split(text, "Verification:")[0]
	for _, absent := range []string{"reasoning (included in output)", "tool (estimated input subset)", "peak-input (context occupancy)", "total="} {
		if strings.Contains(executionSection, absent) {
			t.Errorf("invented token value %q", absent)
		}
	}
}

// These boundary cases catch byte-based truncation and an off-by-one marker.
func TestGet_ActionTruncation(t *testing.T) {
	for _, field := range []string{"output", "error"} {
		for _, n := range []int{499, 500, 501} {
			t.Run(fmt.Sprintf("%s/%d", field, n), func(t *testing.T) {
				streams, out, _ := fakeStreams()
				p := testAgenticRun("fix", "demo")
				p.Status.Steps.Execution.Results = []agenticv1alpha1.StepResultRef{{Name: "exec"}}
				a := agenticv1alpha1.ExecutionAction{Type: "patch", Description: "change", Outcome: "Succeeded", Output: strings.Repeat("界", n)}
				if field == "error" {
					a.Outcome = "Failed"
					a.Error = a.Output
					a.Output = ""
				}
				r := &agenticv1alpha1.ExecutionResult{ObjectMeta: metav1.ObjectMeta{Name: "exec", Namespace: "demo"}, Status: agenticv1alpha1.ExecutionResultStatus{ActionsTaken: []agenticv1alpha1.ExecutionAction{a}}}
				o := &GetOptions{client: fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(p, r).Build(), name: "fix", namespace: "demo", IOStreams: streams}
				if err := o.Run(context.Background()); err != nil {
					t.Fatal(err)
				}
				text := out.String()
				if !utf8.ValidString(text) || !strings.Contains(text, strings.Repeat("界", min(n, 500))) {
					t.Fatalf("invalid or missing content: %s", text)
				}
				if n == 501 {
					if strings.Contains(text, strings.Repeat("界", 501)) || !strings.Contains(text, "oc get executionresult exec -n demo -o yaml") || !strings.Contains(text, "truncated") {
						t.Errorf("incorrect truncation: %s", text)
					}
				} else if strings.Contains(text, "truncated") {
					t.Errorf("unnecessary truncation: %s", text)
				}
			})
		}
	}
}

// Read errors must remain distinguishable and cannot suppress later sections.
func TestGet_ResultReadErrors(t *testing.T) {
	for _, kind := range []string{"analysis", "execution", "verification"} {
		for _, reason := range []string{"missing", "forbidden", "unavailable"} {
			t.Run(kind+"/"+reason, func(t *testing.T) {
				streams, out, _ := fakeStreams()
				p := testAgenticRun("fix", "demo")
				refs := []agenticv1alpha1.StepResultRef{{Name: "unreadable", Outcome: "Failed"}, {Name: "later"}}
				switch kind {
				case "analysis":
					p.Status.Steps.Analysis.Results = refs
				case "execution":
					p.Status.Steps.Execution.Results = refs
				case "verification":
					p.Status.Steps.Verification.Results = refs
				}
				fc := fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(p).WithInterceptorFuncs(interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if key.Name != "unreadable" {
						return c.Get(ctx, key, obj, opts...)
					}
					resource := schema.GroupResource{Group: "agentic.openshift.io", Resource: kind + "results"}
					switch reason {
					case "missing":
						return apierrors.NewNotFound(resource, key.Name)
					case "forbidden":
						return apierrors.NewForbidden(resource, key.Name, fmt.Errorf("access denied"))
					default:
						return fmt.Errorf("API unavailable")
					}
				}}).Build()
				o := &GetOptions{client: fc, name: "fix", namespace: "demo", IOStreams: streams}
				if err := o.Run(context.Background()); err != nil {
					t.Fatal(err)
				}
				want := map[string]string{"missing": "Details unavailable: result not found", "forbidden": "access denied", "unavailable": "API unavailable"}[reason]
				text := out.String()
				for _, value := range []string{want, "unreadable (outcome=Failed)", "later", "Verification:"} {
					if !strings.Contains(text, value) {
						t.Errorf("missing %q: %s", value, text)
					}
				}
			})
		}
	}
}

// A failed stdout write must surface as a command error, not a silent nil.
type failingWriter struct {
	after  int
	writes int
}

func (f *failingWriter) Write(p []byte) (int, error) {
	if f.writes >= f.after {
		return 0, fmt.Errorf("simulated stdout failure")
	}
	f.writes++
	return len(p), nil
}

func TestGet_OutputWriteErrorFails(t *testing.T) {
	p := testAgenticRun("fix", "demo")
	p.Status.Steps.Execution.Results = []agenticv1alpha1.StepResultRef{{Name: "exec"}}
	r := &agenticv1alpha1.ExecutionResult{ObjectMeta: metav1.ObjectMeta{Name: "exec", Namespace: "demo"}, Status: agenticv1alpha1.ExecutionResultStatus{ActionsTaken: []agenticv1alpha1.ExecutionAction{{Type: "patch", Description: "change", Outcome: "Succeeded", Output: "done"}}}}
	fc := fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(p, r).Build()
	streams, _, _ := fakeStreams()
	streams.Out = &failingWriter{after: 3}
	o := &GetOptions{client: fc, name: "fix", namespace: "demo", IOStreams: streams}
	if err := o.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "simulated stdout failure") {
		t.Fatalf("expected write error from Run, got: %v", err)
	}
}

// Stored agent text must never inject raw terminal control sequences.
func TestGet_EscapesTerminalControlCharacters(t *testing.T) {
	streams, out, _ := fakeStreams()
	p := testAgenticRun("fix", "demo")
	p.Status.Steps.Execution.Results = []agenticv1alpha1.StepResultRef{{Name: "exec"}}
	p.Status.Steps.Verification.Results = []agenticv1alpha1.StepResultRef{{Name: "ver"}}
	exec := &agenticv1alpha1.ExecutionResult{ObjectMeta: metav1.ObjectMeta{Name: "exec", Namespace: "demo"}, Status: agenticv1alpha1.ExecutionResultStatus{
		ActionsTaken: []agenticv1alpha1.ExecutionAction{
			{Type: "pa\u001btch", Description: "desc with \u001b[31m red \u001b[0m text", Outcome: "Succeeded", Output: "first line\nsecond \u001b[2K\r clear \u0007 bell \u009b31m C1"},
		},
	}}
	ver := &agenticv1alpha1.VerificationResult{ObjectMeta: metav1.ObjectMeta{Name: "ver", Namespace: "demo"}, Status: agenticv1alpha1.VerificationResultStatus{
		Checks: []agenticv1alpha1.VerifyCheck{{Name: "ch\u001beck", Source: "src", Value: "val", Result: "Passed"}},
	}}
	o := &GetOptions{client: fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(p, exec, ver).Build(), name: "fix", namespace: "demo", IOStreams: streams}
	if err := o.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	// Scan the Result-detail sections only: the pre-existing Phase line carries
	// the CLI's own ANSI color codes, which are not stored agent text.
	details := text[strings.Index(text, "Analysis:"):]
	for i, r := range details {
		if (r < 0x20 && r != '\n' && r != '\t') || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			t.Fatalf("raw control character %q at index %d leaked into output:\n%q", r, i, text)
		}
	}
	for _, want := range []string{
		"Action: pa\\x1btch", // action type header
		"desc with \\x1b[31m red \\x1b[0m text",
		"second \\x1b[2K\\x0d clear \\x07 bell \\u009b31m C1", // output value
		"Check: ch\\x1beck",                                   // check name header
	} {
		if !strings.Contains(text, want) {
			t.Errorf("expected escaped form %q in output:\n%s", want, text)
		}
	}
	// A stored line break must survive as a real newline with indentation.
	if !strings.Contains(text, "first line\n        second ") {
		t.Errorf("expected preserved, indented line break in output:\n%q", text)
	}
}

// Structured output must not require permission to read child Results.
func TestGet_StructuredDoesNotReadResults(t *testing.T) {
	for _, format := range []string{"json", "yaml"} {
		t.Run(format, func(t *testing.T) {
			streams, out, _ := fakeStreams()
			p := testAgenticRun("fix", "demo")
			p.Status.Steps.Analysis.Results = []agenticv1alpha1.StepResultRef{{Name: "analysis"}}
			p.Status.Steps.Execution.Results = []agenticv1alpha1.StepResultRef{{Name: "execution"}}
			p.Status.Steps.Verification.Results = []agenticv1alpha1.StepResultRef{{Name: "verification"}}
			reads := 0
			fc := fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(p).WithInterceptorFuncs(interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*agenticv1alpha1.AgenticRun); !ok {
					reads++
					return fmt.Errorf("result access forbidden")
				}
				return c.Get(ctx, key, obj, opts...)
			}}).Build()
			original := &agenticv1alpha1.AgenticRun{}
			if err := fc.Get(context.Background(), client.ObjectKeyFromObject(p), original); err != nil {
				t.Fatal(err)
			}
			o := &GetOptions{client: fc, name: "fix", namespace: "demo", output: format, IOStreams: streams}
			if err := o.Run(context.Background()); err != nil {
				t.Fatal(err)
			}
			var got, want any
			if err := yaml.Unmarshal(out.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			b, err := json.Marshal(original)
			if err != nil {
				t.Fatal(err)
			}
			if err := yaml.Unmarshal(b, &want); err != nil {
				t.Fatal(err)
			}
			if reads != 0 || !reflect.DeepEqual(got, want) {
				t.Fatalf("structured output changed or fetched Results: reads=%d\n%s", reads, out.String())
			}
		})
	}
}

func TestGet_BasicDetail(t *testing.T) {
	streams, out, _ := fakeStreams()
	p := testAgenticRunWithStatus("fix-crash", "default", agenticv1alpha1.AgenticRunPhasePending)

	fc := fake.NewClientBuilder().WithScheme(testScheme()).
		WithObjects(p).Build()

	o := &GetOptions{
		client:    fc,
		name:      "fix-crash",
		namespace: "default",
		IOStreams: streams,
	}
	if err := o.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	output := out.String()
	for _, want := range []string{"Name:", "fix-crash", "Namespace:", "default", "Phase:", "Pending"} {
		if !strings.Contains(output, want) {
			t.Errorf("expected %q in output, got:\n%s", want, output)
		}
	}
}

func TestGet_WithAnalysisResults(t *testing.T) {
	streams, out, _ := fakeStreams()
	p := testAgenticRunWithStatus("fix-crash", "default", agenticv1alpha1.AgenticRunPhaseExecuting)
	p.Status.Steps.Analysis = agenticv1alpha1.AnalysisStepStatus{
		Conditions: []metav1.Condition{
			{Type: "Analyzed", Status: metav1.ConditionTrue, Reason: "Success", LastTransitionTime: metav1.Now()},
		},
		Results: []agenticv1alpha1.StepResultRef{{Name: "fix-crash-analysis-1", Outcome: agenticv1alpha1.ActionOutcomeSucceeded}},
	}

	fc := fake.NewClientBuilder().WithScheme(testScheme()).
		WithObjects(p).Build()

	o := &GetOptions{
		client:    fc,
		name:      "fix-crash",
		namespace: "default",
		IOStreams: streams,
	}
	if err := o.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	output := out.String()
	if !strings.Contains(output, "fix-crash-analysis-1") {
		t.Error("expected result ref name in output")
	}
}

func TestGet_WithExecutionResults(t *testing.T) {
	streams, out, _ := fakeStreams()
	p := testAgenticRunWithStatus("fix-crash", "default", agenticv1alpha1.AgenticRunPhaseExecuting)
	p.Status.Steps.Execution = agenticv1alpha1.ExecutionStepStatus{
		Conditions: []metav1.Condition{
			{Type: "Executed", Status: metav1.ConditionUnknown, Reason: "InProgress", LastTransitionTime: metav1.Now()},
		},
		Results: []agenticv1alpha1.StepResultRef{{Name: "fix-crash-execution-1", Outcome: agenticv1alpha1.ActionOutcomeSucceeded}},
	}

	fc := fake.NewClientBuilder().WithScheme(testScheme()).
		WithObjects(p).Build()

	o := &GetOptions{
		client:    fc,
		name:      "fix-crash",
		namespace: "default",
		IOStreams: streams,
	}
	if err := o.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	output := out.String()
	if !strings.Contains(output, "fix-crash-execution-1") {
		t.Error("expected execution result ref in output")
	}
}

func TestGet_WithVerificationResults(t *testing.T) {
	streams, out, _ := fakeStreams()
	p := testAgenticRunWithStatus("fix-crash", "default", agenticv1alpha1.AgenticRunPhaseVerifying)
	p.Status.Steps.Verification = agenticv1alpha1.VerificationStepStatus{
		Conditions: []metav1.Condition{
			{Type: "Verified", Status: metav1.ConditionTrue, Reason: "AllPassed", LastTransitionTime: metav1.Now()},
		},
		Results: []agenticv1alpha1.StepResultRef{{Name: "fix-crash-verification-1", Outcome: agenticv1alpha1.ActionOutcomeSucceeded}},
	}

	fc := fake.NewClientBuilder().WithScheme(testScheme()).
		WithObjects(p).Build()

	o := &GetOptions{
		client:    fc,
		name:      "fix-crash",
		namespace: "default",
		IOStreams: streams,
	}
	if err := o.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	output := out.String()
	if !strings.Contains(output, "fix-crash-verification-1") {
		t.Error("expected verification result ref in output")
	}
}

func TestGet_WithConditions(t *testing.T) {
	streams, out, _ := fakeStreams()
	p := testAgenticRunWithStatus("fix-crash", "default", agenticv1alpha1.AgenticRunPhaseCompleted)
	p.Status.Conditions = []metav1.Condition{
		{Type: "Analyzed", Status: metav1.ConditionTrue, Reason: "Success", LastTransitionTime: metav1.Now()},
		{Type: "Approved", Status: metav1.ConditionTrue, Reason: "UserApproved", LastTransitionTime: metav1.Now()},
	}

	fc := fake.NewClientBuilder().WithScheme(testScheme()).
		WithObjects(p).Build()

	o := &GetOptions{
		client:    fc,
		name:      "fix-crash",
		namespace: "default",
		IOStreams: streams,
	}
	if err := o.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	output := out.String()
	if !strings.Contains(output, "Conditions:") {
		t.Error("expected conditions section")
	}
	if !strings.Contains(output, "Analyzed") {
		t.Error("expected Analyzed condition")
	}
}

func TestGet_JSONOutput(t *testing.T) {
	streams, out, _ := fakeStreams()
	p := testAgenticRunWithStatus("fix-crash", "default", agenticv1alpha1.AgenticRunPhasePending)

	fc := fake.NewClientBuilder().WithScheme(testScheme()).
		WithObjects(p).Build()

	o := &GetOptions{
		client:    fc,
		name:      "fix-crash",
		namespace: "default",
		output:    "json",
		IOStreams: streams,
	}
	if err := o.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if !strings.Contains(out.String(), `"request"`) || !strings.Contains(out.String(), `"fix-crash"`) {
		t.Errorf("expected JSON output with run fields, got:\n%s", out.String())
	}
}

func TestGet_NotFound(t *testing.T) {
	streams, _, _ := fakeStreams()
	fc := fake.NewClientBuilder().WithScheme(testScheme()).Build()

	o := &GetOptions{
		client:    fc,
		name:      "nonexistent",
		namespace: "default",
		IOStreams: streams,
	}
	err := o.Run(context.Background())
	if err == nil {
		t.Fatal("expected error for nonexistent run")
	}
	if !strings.Contains(err.Error(), "nonexistent") {
		t.Errorf("error should mention run name, got: %v", err)
	}
}

func TestGet_StepStatusFromConditions(t *testing.T) {
	streams, out, _ := fakeStreams()
	p := testAgenticRunWithStatus("fix-crash", "default", agenticv1alpha1.AgenticRunPhaseAnalyzing)
	p.Status.Steps.Analysis = agenticv1alpha1.AnalysisStepStatus{
		Conditions: []metav1.Condition{
			{Type: "Analyzed", Status: metav1.ConditionUnknown, Reason: "InProgress", LastTransitionTime: metav1.Now()},
		},
	}

	fc := fake.NewClientBuilder().WithScheme(testScheme()).
		WithObjects(p).Build()

	o := &GetOptions{
		client:    fc,
		name:      "fix-crash",
		namespace: "default",
		IOStreams: streams,
	}
	if err := o.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	output := out.String()
	if !strings.Contains(output, "Unknown") {
		t.Error("expected Unknown status for in-progress analysis")
	}
	if !strings.Contains(output, "InProgress") {
		t.Error("expected InProgress reason")
	}
}

func TestGet_NoStepConditions(t *testing.T) {
	streams, out, _ := fakeStreams()
	p := testAgenticRunWithStatus("fix-crash", "default", agenticv1alpha1.AgenticRunPhasePending)

	fc := fake.NewClientBuilder().WithScheme(testScheme()).
		WithObjects(p).Build()

	o := &GetOptions{
		client:    fc,
		name:      "fix-crash",
		namespace: "default",
		IOStreams: streams,
	}
	if err := o.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	output := out.String()
	// When no conditions, step status should show "-"
	if !strings.Contains(output, "Analysis:          -") {
		t.Errorf("expected '-' for analysis with no conditions, got:\n%s", output)
	}
}
