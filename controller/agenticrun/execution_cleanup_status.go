package agenticrun

import (
	"context"
	"errors"
	"fmt"

	api "github.com/openshift/lightspeed-agentic-operator/api/v1alpha1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Scoped to one synchronous release/reconcile, never shared between runs. The
// other cleanup layers may return unrelated errors (or skip spoke IO entirely).
type executionCleanupReport struct {
	attempted    bool
	failures     []error
	expiredStamp string
}
type executionReportKey struct{}

func executionReport(ctx context.Context) *executionCleanupReport {
	report, _ := ctx.Value(executionReportKey{}).(*executionCleanupReport)
	return report
}

func (p *executionCleanupReport) persist(ctx context.Context, r *AgenticRunReconciler, key client.ObjectKey, uid types.UID) error {
	if !p.attempted && p.expiredStamp == "" {
		return nil
	}
	// Retry only the hub read/merge: release may already have completed and
	// there need not be another reconcile while the run awaits approval.
	return retry.OnError(retry.DefaultBackoff, isTransient, func() error {
		var run api.AgenticRun
		if err := r.APIReader.Get(ctx, key, &run); err != nil {
			return client.IgnoreNotFound(err)
		}
		if run.UID != uid || HasAcceptedStop(&run) {
			return nil
		}
		prev := meta.FindStatusCondition(run.Status.Conditions, api.AgenticRunConditionSpokeExecutionRBACCleaned)
		cond := metav1.Condition{Type: api.AgenticRunConditionSpokeExecutionRBACCleaned, Status: metav1.ConditionFalse, ObservedGeneration: run.Generation}
		switch {
		case len(p.failures) > 0:
			cond.Reason = "CleanupFailed"
			example := p.failures[0]
			for _, err := range p.failures {
				if errors.Is(err, errUnexpectedOwnership) {
					cond.Reason = "OwnershipConflict"
					example = err
					break
				}
			}
			cond.Message = fmt.Sprintf("%d execution RBAC cleanup failure(s); %.768s", len(p.failures), example.Error())
		case prev == nil || prev.Status != metav1.ConditionFalse:
			return nil
		case p.attempted:
			cond.Status = metav1.ConditionTrue
			cond.Reason = "CleanupSucceeded"
			cond.Message = "Spoke execution RBAC cleanup succeeded"
		default:
			cond.Message = prev.Message
			cond.Reason = prev.Reason
		}
		if p.expiredStamp != "" && terminalSpokeStamp(&run) == p.expiredStamp && cond.Status == metav1.ConditionFalse {
			cond.Reason = "RetryWindowExpired"
		}
		base := run.DeepCopy()
		if !meta.SetStatusCondition(&run.Status.Conditions, cond) {
			return nil
		}
		return client.IgnoreNotFound(r.Status().Patch(ctx, &run, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})))
	})
}
