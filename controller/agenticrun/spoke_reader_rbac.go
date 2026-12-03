package agenticrun

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	agenticv1alpha1 "github.com/openshift/lightspeed-agentic-operator/api/v1alpha1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/validation/path"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	ErrListSpokeReaderBindings = "list spoke reader ClusterRoleBindings"
	ErrReadSpokeReaderRole     = "read spoke reader ClusterRole"
)

// discoverSpokeReaderRoles uses only the supplied spoke reader, never the local
// binding cache. No grants may be used if a matching reference cannot be read.
func discoverSpokeReaderRoles(ctx context.Context, c client.Reader) ([]rbacv1.RoleRef, error) {
	var bindings rbacv1.ClusterRoleBindingList
	if err := c.List(ctx, &bindings); err != nil {
		return nil, fmt.Errorf("%s: %w", ErrListSpokeReaderBindings, err)
	}
	sources := map[rbacv1.RoleRef][]string{}
	for i := range bindings.Items {
		b := &bindings.Items[i]
		if !readerBindingReferencesServiceAccount(b, spokeManagedNamespace) {
			continue
		}
		ref := b.RoleRef
		if ref.APIGroup != rbacv1.GroupName || ref.Kind != "ClusterRole" || ref.Name == "" || len(path.IsValidPathSegmentName(ref.Name)) != 0 {
			return nil, fmt.Errorf("spoke ClusterRoleBinding %q has invalid reader RoleRef %+v", b.Name, ref)
		}
		sources[ref] = append(sources[ref], b.Name)
	}
	var eligible []rbacv1.RoleRef
	for ref, names := range sources {
		var role rbacv1.ClusterRole
		if err := c.Get(ctx, client.ObjectKey{Name: ref.Name}, &role); err != nil {
			return nil, fmt.Errorf("%s %q referenced by %v: %w", ErrReadSpokeReaderRole, ref.Name, names, err)
		}
		if err := validateSpokeReaderRole(&role); err != nil {
			logf.FromContext(ctx).Info("Skipping unsafe spoke reader role", "bindings", names, "role", ref.Name, "reason", err.Error())
			continue
		}
		eligible = append(eligible, ref)
	}
	if len(eligible) == 0 {
		return nil, fmt.Errorf("no eligible reader ClusterRoles bound to ServiceAccount %s/%s on spoke", spokeManagedNamespace, defaultSandboxSA)
	}
	sort.Slice(eligible, func(i, j int) bool { return eligible[i].Name < eligible[j].Name })
	return eligible, nil
}

type spokeReaderCollision struct{ cluster, name string }

func (e *spokeReaderCollision) Error() string {
	return fmt.Sprintf("spoke %q reader binding %q conflicts with expected grant", e.cluster, e.name)
}

func expectedReaderSubject(run *agenticv1alpha1.AgenticRun, step, ns string) rbacv1.Subject {
	return rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: sandboxSAName(run, step), Namespace: ns}
}

func ownedReaderBinding(b *rbacv1.ClusterRoleBinding, run *agenticv1alpha1.AgenticRun, step, ns string) bool {
	if run.UID == "" || b.Labels[LabelRun] != string(run.UID) || b.Labels[LabelComponent] != "reader-rbac" || len(b.Subjects) != 1 || b.Subjects[0] != expectedReaderSubject(run, step, ns) {
		return false
	}
	for i := range 2 {
		if b.Name == perRunCRBName(string(run.UID), step, i) {
			return b.Labels[LabelStep] == "" || b.Labels[LabelStep] == step
		}
	}
	return b.Labels[LabelStep] == step && b.Name == spokeReaderBindingName(run.UID, step, b.RoleRef)
}

func replaceReaderEntry(ctx context.Context, hub client.Client, run *agenticv1alpha1.AgenticRun, inv spokeReaderInventory, step, from, to string) error {
	names := slices.DeleteFunc(slices.Clone(inv[step]), func(entry string) bool { return entry == from })
	if to != "" {
		names = append(names, to)
	}
	return persistReaderNames(ctx, hub, run, inv, step, names)
}

var errReaderAbsent = errors.New("reader binding not observed")

func removeReaderCandidate(ctx context.Context, run *agenticv1alpha1.AgenticRun, step, name string, spoke *SpokeAccess, observed func() error) error {
	key := client.ObjectKey{Name: name}
	var b rbacv1.ClusterRoleBinding
	if err := spoke.Client.Get(ctx, key, &b); err != nil {
		if apierrors.IsNotFound(err) {
			return errReaderAbsent
		}
		return err
	}
	if !ownedReaderBinding(&b, run, step, spoke.Namespace) {
		return &spokeReaderCollision{run.Spec.TargetCluster, name}
	}
	if observed != nil {
		if err := observed(); err != nil {
			return err
		}
	}
	if err := spoke.Client.Delete(ctx, &b, client.Preconditions{UID: &b.UID, ResourceVersion: &b.ResourceVersion}); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	if err := spoke.Client.Get(ctx, key, &rbacv1.ClusterRoleBinding{}); err != nil {
		return client.IgnoreNotFound(err)
	}
	return fmt.Errorf("spoke reader binding %q still present", name)
}

// pruneReaderBindings also checks the two historical names, even with no inventory.
func pruneReaderBindings(ctx context.Context, hub client.Client, current *agenticv1alpha1.AgenticRun, step string, spoke *SpokeAccess, keep map[string]bool, rollback bool) error {
	inv, err := readSpokeReaderInventory(current)
	if err != nil {
		return err
	}
	var errs []error
	var remaining []string
	for _, entry := range inv[step] {
		name, pending := strings.CutPrefix(entry, pendingReaderPrefix)
		if keep[name] {
			remaining = append(remaining, entry)
			continue
		}
		var observed func() error
		if pending {
			observed = func() error {
				// Persist observation before Delete, so a crash after deletion
				// doesn't leave an unresolvable pending entry.
				if err := replaceReaderEntry(ctx, hub, current, inv, step, entry, name); err != nil {
					return err
				}
				entry = name
				return nil
			}
		}
		err := removeReaderCandidate(ctx, current, step, name, spoke, observed)
		if err == errReaderAbsent && pending {
			remaining = append(remaining, entry)
			if keep != nil {
				errs = append(errs, fmt.Errorf("obsolete reader grant %s has unresolved Create", name))
			}
		} else if err != nil && err != errReaderAbsent {
			errs = append(errs, fmt.Errorf("remove %s: %w", name, err))
			remaining = append(remaining, entry)
		}
	}
	for i := range 2 {
		err := removeReaderCandidate(ctx, current, step, perRunCRBName(string(current.UID), step, i), spoke, nil)
		if err != nil && err != errReaderAbsent {
			errs = append(errs, err)
		}
	}
	// A timed-out Create may commit after rollback observes NotFound. Leave
	// write-ahead names intact for the next setup or release pass.
	if !rollback {
		if err := persistReaderNames(ctx, hub, current, inv, step, remaining); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func cleanupSpokeReaderBindings(ctx context.Context, hub client.Client, run *agenticv1alpha1.AgenticRun, step string, spoke *SpokeAccess, rollback bool) error {
	current := &agenticv1alpha1.AgenticRun{}
	if err := hub.Get(ctx, client.ObjectKeyFromObject(run), current); err != nil {
		return err
	}
	if current.UID != run.UID || !validReaderStep(step) {
		return fmt.Errorf("invalid run identity or phase for spoke reader cleanup")
	}
	return pruneReaderBindings(ctx, hub, current, step, spoke, nil, rollback)
}

func verifyExistingReaderGrant(ctx context.Context, run *agenticv1alpha1.AgenticRun, step, name string, ref rbacv1.RoleRef, spoke *SpokeAccess) (*rbacv1.ClusterRoleBinding, error) {
	existing := &rbacv1.ClusterRoleBinding{}
	if err := spoke.Client.Get(ctx, client.ObjectKey{Name: name}, existing); err != nil {
		return nil, err
	}
	if existing.DeletionTimestamp != nil || existing.RoleRef != ref || !ownedReaderBinding(existing, run, step, spoke.Namespace) {
		return existing, &spokeReaderCollision{run.Spec.TargetCluster, name}
	}
	return existing, nil
}

func (m *SandboxManager) ensureSpokeReaderBindings(ctx context.Context, run *agenticv1alpha1.AgenticRun, step string, spoke *SpokeAccess) error {
	refs, err := discoverSpokeReaderRoles(ctx, spoke.Client)
	if err != nil {
		return err
	}
	current, err := m.requireRunnableRun(ctx, run)
	if err != nil {
		return err
	}
	inv, err := readSpokeReaderInventory(current)
	if err != nil {
		return err
	}
	desired := map[string]bool{}
	for _, ref := range refs {
		name := spokeReaderBindingName(run.UID, step, ref)
		desired[name] = true
		pending := pendingReaderPrefix + name
		// Never send a second Create while the first might still commit.
		// Reusing a confirmed grant needs no new pending intent.
		wasPending := slices.Contains(inv[step], pending)
		if wasPending || slices.Contains(inv[step], name) {
			_, err := verifyExistingReaderGrant(ctx, run, step, name, ref, spoke)
			if err == nil {
				if wasPending {
					if err := replaceReaderEntry(ctx, m.client, current, inv, step, pending, name); err != nil {
						return err
					}
				}
				continue
			}
			if !apierrors.IsNotFound(err) || wasPending {
				return fmt.Errorf("locate recorded reader grant %s: %w", name, err)
			}
		}
		if err := replaceReaderEntry(ctx, m.client, current, inv, step, name, pending); err != nil {
			return err
		}
		latest, err := m.requireRunnableRun(ctx, run)
		if err != nil {
			// No request was sent. A conflicting inventory update wins.
			return errors.Join(err, replaceReaderEntry(ctx, m.client, current, inv, step, pending, ""))
		}
		if latest.Annotations[spokeReaderAnnotation] != current.Annotations[spokeReaderAnnotation] {
			return fmt.Errorf("spoke reader inventory changed before grant")
		}
		labels := spokeLabels(string(run.UID), run.Name, run.Spec.TargetCluster, "reader-rbac")
		labels[LabelStep] = step
		b := &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
			RoleRef:    ref,
			Subjects:   []rbacv1.Subject{expectedReaderSubject(run, step, spoke.Namespace)},
		}
		if err := spoke.createReaderBinding(ctx, b); err != nil {
			if !apierrors.IsAlreadyExists(err) {
				if definitiveCreateRejection(err) {
					return errors.Join(err, replaceReaderEntry(ctx, m.client, current, inv, step, pending, ""))
				}
				return err
			}
			existing, err := verifyExistingReaderGrant(ctx, run, step, name, ref, spoke)
			if err != nil {
				// This single POST was rejected, with no earlier unresolved POST.
				if apierrors.IsNotFound(err) {
					return errors.Join(err, replaceReaderEntry(ctx, m.client, current, inv, step, pending, ""))
				}
				// A live, explicitly foreign run UID rules out a grant to clean up.
				if existing != nil && existing.DeletionTimestamp == nil {
					if uid := existing.Labels[LabelRun]; uid != "" && uid != string(run.UID) {
						return errors.Join(err, replaceReaderEntry(ctx, m.client, current, inv, step, pending, ""))
					}
				}
				return err
			}
		}
		if err := replaceReaderEntry(ctx, m.client, current, inv, step, pending, name); err != nil {
			return err
		}
	}
	return pruneReaderBindings(ctx, m.client, current, step, spoke, desired, false)
}

// validateSpokeReaderRole checks effective Rules, including aggregate role rules.
// Keep this policy aligned with the hub provisioner's reader role boundary.
func validateSpokeReaderRole(role *rbacv1.ClusterRole) error {
	switch role.Name {
	case "cluster-reader", "cluster-monitoring-view":
		return nil
	}
	for _, rule := range role.Rules {
		for _, verb := range rule.Verbs {
			switch verb {
			case "get", "list", "watch":
			default:
				return fmt.Errorf("prohibited verb %q", verb)
			}
		}
		for _, group := range rule.APIGroups {
			switch strings.TrimSpace(group) {
			case rbacv1.GroupName, "*":
				if len(rule.Resources) > 0 {
					return fmt.Errorf("RBAC resource access via group %q", group)
				}
			case "", "core", "v1", "core/v1":
				for _, res := range rule.Resources {
					if res == "*" || res == "secrets" || strings.HasPrefix(res, "secrets/") || strings.HasPrefix(res, "*/") {
						return fmt.Errorf("core Secret access via resource %q", res)
					}
				}
			}
		}
	}
	return nil
}
