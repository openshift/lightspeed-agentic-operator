package run

import (
	"context"
	"fmt"
	"strings"

	agenticv1alpha1 "github.com/openshift/lightspeed-agentic-operator/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const actionContentLimit = 500

// getResult preserves the run summary even when a child is missing or unreadable.
// Read errors print a diagnostic and return false; only output write errors return an error.
func (o *GetOptions) getResult(ctx context.Context, namespace, name string, result client.Object) (bool, error) {
	if err := o.client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, result); err != nil {
		if apierrors.IsNotFound(err) {
			_, werr := fmt.Fprintln(o.Out, "    Details unavailable: result not found")
			return false, werr
		}
		_, werr := fmt.Fprintf(o.Out, "    Details unavailable: %v\n", err)
		return false, werr
	}
	return true, nil
}

func (o *GetOptions) printAnalysisResult(status agenticv1alpha1.AnalysisResultStatus) error {
	if err := o.printDiagnosis("    ", status.Diagnosis); err != nil {
		return err
	}
	for _, option := range status.Options {
		if err := o.printResultField("    ", "Option", option.Title); err != nil {
			return err
		}
		if err := o.printDiagnosis("      ", option.Diagnosis); err != nil {
			return err
		}
	}
	return o.printResultUsage(status.TokenUsage, status.FailureReason)
}

func (o *GetOptions) printDiagnosis(indent string, diagnosis agenticv1alpha1.DiagnosisResult) error {
	if err := o.printResultField(indent, "Diagnosis", diagnosis.Summary); err != nil {
		return err
	}
	return o.printResultField(indent, "Root cause", diagnosis.RootCause)
}

func (o *GetOptions) printExecutionResult(result *agenticv1alpha1.ExecutionResult) error {
	for _, action := range result.Status.ActionsTaken {
		if _, err := fmt.Fprintf(o.Out, "    Action: %s (outcome=%s)\n", escapeControlChars(action.Type), action.Outcome); err != nil {
			return err
		}
		if err := o.printResultField("      ", "Description", action.Description); err != nil {
			return err
		}
		content := action.Output
		if action.Outcome == agenticv1alpha1.ActionOutcomeFailed {
			content = action.Error
		}
		if err := o.printActionContent(action.Outcome, content, result); err != nil {
			return err
		}
	}
	return o.printResultUsage(result.Status.TokenUsage, result.Status.FailureReason)
}

func (o *GetOptions) printActionContent(outcome agenticv1alpha1.ActionOutcome, value string, result *agenticv1alpha1.ExecutionResult) error {
	label := "Output"
	if outcome == agenticv1alpha1.ActionOutcomeFailed {
		label = "Error"
	}
	content := []rune(value)
	if len(content) > actionContentLimit {
		value = string(content[:actionContentLimit]) + fmt.Sprintf("\n… (truncated; use: oc get executionresult %s -n %s -o yaml)", result.Name, result.Namespace)
	}
	return o.printResultField("      ", label, value)
}

func (o *GetOptions) printVerificationResult(status agenticv1alpha1.VerificationResultStatus) error {
	for _, check := range status.Checks {
		if _, err := fmt.Fprintf(o.Out, "    Check: %s (result=%s)\n", escapeControlChars(check.Name), check.Result); err != nil {
			return err
		}
		if err := o.printResultField("      ", "Source", check.Source); err != nil {
			return err
		}
		if err := o.printResultField("      ", "Value", check.Value); err != nil {
			return err
		}
	}
	return o.printResultUsage(status.TokenUsage, status.FailureReason)
}

// Optional token counts preserve explicit zero without inventing absent values.
func (o *GetOptions) printResultUsage(usage agenticv1alpha1.TokenUsage, failureReason string) error {
	var fields []string
	for _, field := range []struct {
		name  string
		value *int64
	}{
		{"input", usage.InputTokens},
		{"output", usage.OutputTokens},
		{"reasoning (included in output)", usage.ReasoningTokens},
		{"tool (estimated input subset)", usage.ToolTokens},
		{"peak-input (context occupancy)", usage.PeakInputTokens},
	} {
		if field.value != nil {
			fields = append(fields, fmt.Sprintf("%s=%d", field.name, *field.value))
		}
	}
	if usage.Model != "" {
		fields = append(fields, "model="+usage.Model)
	}
	if err := o.printResultField("    ", "Tokens", strings.Join(fields, " ")); err != nil {
		return err
	}
	return o.printResultField("    ", "Failure reason", failureReason)
}

// Indent continuation lines so multiline Result content stays under its label.
// Stored agent text is escaped so terminal control sequences cannot rewrite
// the display; ordinary line breaks are preserved.
func (o *GetOptions) printResultField(indent, label, value string) error {
	if value == "" {
		return nil
	}
	value = strings.ReplaceAll(escapeControlChars(value), "\n", "\n"+indent+"  ")
	_, err := fmt.Fprintf(o.Out, "%s%s: %s\n", indent, label, value)
	return err
}

// escapeControlChars renders C0/C1 control characters and DEL as visible Go
// escape sequences. Newlines and tabs pass through unchanged.
func escapeControlChars(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\n' || r == '\t':
			b.WriteRune(r)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, "\\x%02x", r)
		case r >= 0x80 && r <= 0x9f:
			fmt.Fprintf(&b, "\\u%04x", r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}
