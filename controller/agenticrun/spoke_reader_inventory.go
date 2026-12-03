package agenticrun

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	agenticv1alpha1 "github.com/openshift/lightspeed-agentic-operator/api/v1alpha1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const suspensionReaderEvidence = "agentic.openshift.io/suspension-spoke-reader-evidence"
const spokeReaderAnnotation = "agentic.openshift.io/spoke-reader-bindings"

// Bare names (including pre-upgrade inventory) use normal confirmed-absence
// cleanup. Only a pending entry can represent an in-flight Create.
const pendingReaderPrefix = "pending:"

type spokeReaderInventory map[string][]string

func spokeReaderPrefix(uid types.UID, step string) string {
	return fmt.Sprintf("ls-reader-%s-%s-r", stepAbbrev(step), uid)
}

func spokeReaderBindingName(uid types.UID, step string, ref rbacv1.RoleRef) string {
	encoded, _ := json.Marshal([3]string{ref.APIGroup, ref.Kind, ref.Name})
	digest := sha256.Sum256(encoded)
	return spokeReaderPrefix(uid, step) + hex.EncodeToString(digest[:16])
}

func validReaderStep(step string) bool {
	switch step {
	case "analysis", "execution", "verification", "escalation":
		return true
	}
	return false
}

func readSpokeReaderInventory(run *agenticv1alpha1.AgenticRun) (spokeReaderInventory, error) {
	inv := spokeReaderInventory{}
	raw, ok := run.Annotations[spokeReaderAnnotation]
	if !ok {
		return inv, nil
	}
	if err := json.Unmarshal([]byte(raw), &inv); err != nil || inv == nil {
		return nil, fmt.Errorf("invalid %s JSON object", spokeReaderAnnotation)
	}
	for step, names := range inv {
		if !validReaderStep(step) || names == nil {
			return nil, fmt.Errorf("invalid spoke reader phase entry %q", step)
		}
		for _, name := range names {
			prefix := spokeReaderPrefix(run.UID, step)
			suffix, ok := strings.CutPrefix(strings.TrimPrefix(name, pendingReaderPrefix), prefix)
			if !ok || len(suffix) != 32 || strings.Trim(suffix, "0123456789abcdef") != "" {
				return nil, fmt.Errorf("invalid spoke reader candidate %q for %s", name, step)
			}
		}
	}
	return inv, nil
}

func persistReaderNames(ctx context.Context, hub client.Client, current *agenticv1alpha1.AgenticRun, inv spokeReaderInventory, step string, names []string) error {
	if !validReaderStep(step) {
		return fmt.Errorf("invalid spoke reader phase %q", step)
	}
	next := current.DeepCopy()
	names = slices.Clone(names)
	slices.Sort(names)
	names = slices.Compact(names)
	updated := maps.Clone(inv)
	if len(names) == 0 {
		delete(updated, step)
	} else {
		updated[step] = names
	}
	encoded, err := json.Marshal(updated)
	if err != nil {
		return err
	}
	if len(updated) == 0 {
		delete(next.Annotations, spokeReaderAnnotation)
	} else {
		if next.Annotations == nil {
			next.Annotations = map[string]string{}
		}
		next.Annotations[spokeReaderAnnotation] = string(encoded)
	}
	// Even an unchanged inventory must pass the resourceVersion check: a
	// cached cleanup read may predate a write-ahead patch from setup.
	if err := hub.Patch(ctx, next, client.MergeFromWithOptions(current, client.MergeFromWithOptimisticLock{})); err != nil {
		return err
	}
	*current = *next
	if len(names) == 0 {
		delete(inv, step)
	} else {
		inv[step] = names
	}
	return nil
}
