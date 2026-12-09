//go:build mc_product_e2e

package mcproducte2e

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"sort"
	"testing"
	"time"

	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// seed SA named by hub-provisioned and administrator-created baseline bindings
	seedName           = "lightspeed-agent"
	baselineTimeout    = 3 * time.Minute
	rbacAPIGroup       = "rbac.authorization.k8s.io"
	clusterRoleKind    = "ClusterRole"
	performanceGroup   = "performance.openshift.io"
	performanceProfile = "performanceprofiles"
	tunedGroup         = "tuned.openshift.io"
	tunedResource      = "tuneds"
	// probe CRD used when the spoke does not serve the Node Tuning Operator APIs
	probeGroupSuffix = ".e2e.lightspeed.openshift.io"
	probeResource    = "baselineprobes"
	// forceProbeEnv makes the test use the probe CRD even when the NTO APIs are served
	forceProbeEnv = "MC_E2E_FORCE_PROBE_CRD"
)

// readerTarget is a custom resource that only an administrator-added reader role grants
type readerTarget struct {
	suffix, group, resource string
}

// nodeTuningTargets are the motivating OpenShift resources (spec rule 24)
var nodeTuningTargets = []readerTarget{
	{"performanceprofile-reader", performanceGroup, performanceProfile},
	{"tuned-reader", tunedGroup, tunedResource},
}

// nodeTuningServed reports whether the spoke serves PerformanceProfile and Tuned;
// HyperShift hosted clusters, for example, may not
func nodeTuningServed(spoke client.Client) (bool, error) {
	for _, gk := range []schema.GroupKind{
		{Group: performanceGroup, Kind: "PerformanceProfile"},
		{Group: tunedGroup, Kind: "Tuned"},
	} {
		if _, err := spoke.RESTMapper().RESTMapping(gk); err != nil {
			if meta.IsNoMatchError(err) {
				return false, nil
			}
			return false, fmt.Errorf("discover %s on the spoke: %w", gk, err)
		}
	}
	return true, nil
}

// useProbeCRD decides whether the test inspects a test-owned CRD instead of PerformanceProfile/Tuned
func useProbeCRD(spoke client.Client) (bool, string, error) {
	if os.Getenv(forceProbeEnv) == "true" {
		return true, forceProbeEnv + "=true", nil
	}
	served, err := nodeTuningServed(spoke)
	if err != nil {
		return false, "", err
	}
	if !served {
		return true, "the spoke does not serve PerformanceProfile and Tuned", nil
	}
	return false, "", nil
}

// stock OpenShift defaults the hub provisions when HubConfig omits defaultClusterRoles
var defaultReaderRoles = []string{"cluster-reader", "cluster-monitoring-view"}

type sourceBinding struct {
	uid      types.UID
	roleRef  rbacv1.RoleRef
	subjects []rbacv1.Subject
}

// baseline adds administrator-style reader roles to the target spoke for one run
type baseline struct {
	clusters clusters
	id       string
	roles    []*rbacv1.ClusterRole
	// targets are the custom resources the test roles grant
	targets []readerTarget
	// probe is the test-owned CRD, nil when PerformanceProfile/Tuned are inspected
	probe *apiextensionsv1.CustomResourceDefinition
	// original spec.agentRBAC of the SpokeCluster, restored exactly on cleanup
	original      map[string]interface{}
	originalFound bool
	// seed-subject bindings before the test changed anything
	sources map[string]sourceBinding
	// roles referenced by seed-subject bindings once the test roles are provisioned
	eligible map[string]bool
}

// setupBaseline creates two test-owned reader ClusterRoles on the spoke and adds
// them to SpokeCluster.spec.agentRBAC.additionalClusterRoles. Cleanup is
// registered before the first mutation and runs after the run fixture cleanup.
func setupBaseline(t *testing.T, c clusters) *baseline {
	t.Helper()
	b := &baseline{clusters: c, id: makeID(t)}
	ctx, cancel := context.WithTimeout(context.Background(), baselineTimeout)
	defer cancel()

	sources, err := seedBindings(ctx, c.spoke)
	if err != nil {
		t.Fatalf("snapshot spoke seed bindings: %v", err)
	}
	b.sources = sources
	probe, reason, err := useProbeCRD(c.spoke)
	if err != nil {
		t.Fatal(err)
	}
	b.targets = nodeTuningTargets
	if probe {
		b.probe = b.probeCRD()
		b.targets = []readerTarget{{"baselineprobe-reader", b.probe.Spec.Group, probeResource}}
		// report the substitution instead of claiming PerformanceProfile/Tuned coverage
		t.Logf("PerformanceProfile/Tuned not inspected (%s); using test CRD %s instead", reason, b.probe.Name)
		mustBeAbsent(t, ctx, c.spoke, b.probe.DeepCopy())
	} else {
		t.Logf("inspecting PerformanceProfile and Tuned through added reader roles")
	}
	for _, target := range b.targets {
		b.roles = append(b.roles, b.readerRole(target.suffix, target.group, target.resource))
	}
	for _, role := range b.roles {
		mustBeAbsent(t, ctx, c.spoke, role.DeepCopy())
	}
	registration := b.spokeCluster()
	if err := c.hub.Get(ctx, client.ObjectKeyFromObject(registration), registration); err != nil {
		t.Fatalf("get SpokeCluster/%s: %v", c.name, err)
	}
	original, found, err := unstructured.NestedFieldCopy(registration.Object, "spec", "agentRBAC")
	if err != nil {
		t.Fatalf("read SpokeCluster/%s spec.agentRBAC: %v", c.name, err)
	}
	if found {
		m, ok := original.(map[string]interface{})
		if !ok {
			t.Fatalf("SpokeCluster/%s spec.agentRBAC is not an object", c.name)
		}
		b.original = m
	}
	b.originalFound = found

	t.Cleanup(func() { b.cleanup(t) })

	if b.probe != nil {
		if err := b.createProbe(ctx); err != nil {
			t.Fatalf("create test CRD %s: %v", b.probe.Name, err)
		}
	}
	for _, role := range b.roles {
		if err := c.spoke.Create(ctx, role); err != nil {
			t.Fatalf("create test reader ClusterRole %s: %v", role.Name, err)
		}
	}
	generation, err := b.patchAdditions(ctx)
	if err != nil {
		t.Fatalf("add test reader roles to SpokeCluster/%s: %v", c.name, err)
	}
	if err := b.waitProvisioned(ctx, generation); err != nil {
		t.Fatalf("wait for hub to provision test reader roles on SpokeCluster/%s: %v", c.name, err)
	}
	eligible, err := seedBindings(ctx, c.spoke)
	if err != nil {
		t.Fatalf("list provisioned seed bindings: %v", err)
	}
	b.eligible = map[string]bool{}
	for _, source := range eligible {
		b.eligible[source.roleRef.Name] = true
	}
	for _, role := range b.expectedRoles() {
		if !b.eligible[role] {
			t.Fatalf("spoke has no seed binding for required reader role %s", role)
		}
	}
	return b
}

func (b *baseline) readerRole(suffix, group, resource string) *rbacv1.ClusterRole {
	return &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: "mc-e2e-" + b.id + "-" + suffix, Labels: map[string]string{ownedLabel: b.id}},
		Rules: []rbacv1.PolicyRule{{
			APIGroups: []string{group}, Resources: []string{resource}, Verbs: []string{"get", "list", "watch"},
		}},
	}
}

// probeCRD is a cluster-scoped CRD in a per-run API group, so runs never share it
func (b *baseline) probeCRD() *apiextensionsv1.CustomResourceDefinition {
	group := "p" + b.id + probeGroupSuffix
	preserve := true
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: probeResource + "." + group, Labels: map[string]string{ownedLabel: b.id}},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: group,
			Scope: apiextensionsv1.ClusterScoped,
			Names: apiextensionsv1.CustomResourceDefinitionNames{
				Plural: probeResource, Singular: "baselineprobe", Kind: "BaselineProbe", ListKind: "BaselineProbeList",
			},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name: "v1alpha1", Served: true, Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
					Type: "object", XPreserveUnknownFields: &preserve,
				}},
			}},
		},
	}
}

// createProbe creates the probe CRD and waits until its API is served
func (b *baseline) createProbe(ctx context.Context) error {
	if err := b.clusters.spoke.Create(ctx, b.probe); err != nil {
		return err
	}
	return wait.PollUntilContextTimeout(ctx, pollInterval, baselineTimeout, true, func(ctx context.Context) (bool, error) {
		var crd apiextensionsv1.CustomResourceDefinition
		if err := b.clusters.spoke.Get(ctx, client.ObjectKeyFromObject(b.probe), &crd); err != nil {
			return false, err
		}
		for _, c := range crd.Status.Conditions {
			if c.Type == apiextensionsv1.Established && c.Status == apiextensionsv1.ConditionTrue {
				return true, nil
			}
		}
		return false, nil
	})
}

func (b *baseline) spokeCluster() *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(hubGVK("SpokeCluster"))
	u.SetName(b.clusters.name)
	return u
}

func (b *baseline) testRoleNames() []string {
	names := make([]string, 0, len(b.roles))
	for _, role := range b.roles {
		names = append(names, role.Name)
	}
	return names
}

func (b *baseline) isTestRole(name string) bool {
	for _, role := range b.roles {
		if role.Name == name {
			return true
		}
	}
	return false
}

// expectedRoles must be granted to every phase; other eligible roles may also be granted
func (b *baseline) expectedRoles() []string {
	return append(append([]string{}, defaultReaderRoles...), b.testRoleNames()...)
}

// patchAdditions keeps existing additions and appends the test roles
func (b *baseline) patchAdditions(ctx context.Context) (int64, error) {
	var generation int64
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := b.spokeCluster()
		if err := b.clusters.hub.Get(ctx, client.ObjectKeyFromObject(current), current); err != nil {
			return err
		}
		patched := current.DeepCopy()
		rbac := map[string]interface{}{}
		for k, v := range b.original {
			rbac[k] = v
		}
		var additions []interface{}
		if existing, ok := rbac["additionalClusterRoles"].([]interface{}); ok {
			additions = append(additions, existing...)
		}
		for _, name := range b.testRoleNames() {
			additions = append(additions, name)
		}
		rbac["additionalClusterRoles"] = additions
		if err := unstructured.SetNestedField(patched.Object, rbac, "spec", "agentRBAC"); err != nil {
			return err
		}
		if err := b.clusters.hub.Patch(ctx, patched, client.MergeFromWithOptions(current, client.MergeFromWithOptimisticLock{})); err != nil {
			return err
		}
		generation = patched.GetGeneration()
		return nil
	})
	return generation, err
}

func (b *baseline) waitProvisioned(ctx context.Context, generation int64) error {
	var last string
	err := wait.PollUntilContextTimeout(ctx, pollInterval, baselineTimeout, true, func(ctx context.Context) (bool, error) {
		current := b.spokeCluster()
		if err := b.clusters.hub.Get(ctx, client.ObjectKeyFromObject(current), current); err != nil {
			return false, err
		}
		status, message, observed := condition(current, "Provisioned")
		last = fmt.Sprintf("Provisioned=%s observedGeneration=%d/%d: %s", status, observed, generation, message)
		if observed < generation || status != "True" {
			return false, nil
		}
		sources, err := seedBindings(ctx, b.clusters.spoke)
		if err != nil {
			return false, err
		}
		provisioned := map[string]bool{}
		for _, source := range sources {
			provisioned[source.roleRef.Name] = true
		}
		for _, name := range b.testRoleNames() {
			if !provisioned[name] {
				last = "no hub seed binding for " + name
				return false, nil
			}
		}
		return true, nil
	})
	if err != nil {
		return fmt.Errorf("%w (last: %s)", err, last)
	}
	return nil
}

// condition returns status, message and observedGeneration of an unstructured condition
func condition(u *unstructured.Unstructured, conditionType string) (string, string, int64) {
	conditions, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	for _, raw := range conditions {
		c, ok := raw.(map[string]interface{})
		if !ok || c["type"] != conditionType {
			continue
		}
		status, _ := c["status"].(string)
		message, _ := c["message"].(string)
		observed, _, _ := unstructured.NestedInt64(c, "observedGeneration")
		return status, message, observed
	}
	return "", "", 0
}

// seedBindings lists ClusterRoleBindings naming the exact seed SA as a subject
func seedBindings(ctx context.Context, c client.Client) (map[string]sourceBinding, error) {
	var list rbacv1.ClusterRoleBindingList
	if err := c.List(ctx, &list); err != nil {
		return nil, err
	}
	out := map[string]sourceBinding{}
	for _, crb := range list.Items {
		for _, s := range crb.Subjects {
			if s.Kind == rbacv1.ServiceAccountKind && s.Name == seedName && s.Namespace == managedNamespace {
				out[crb.Name] = sourceBinding{uid: crb.UID, roleRef: crb.RoleRef, subjects: crb.Subjects}
				break
			}
		}
	}
	return out, nil
}

// sourcesUnchanged checks that every pre-test seed binding is intact and that the
// only additional seed bindings reference the test roles
func (b *baseline) sourcesUnchanged(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), resultReadTimeout)
	defer cancel()
	current, err := seedBindings(ctx, b.clusters.spoke)
	if err != nil {
		t.Fatalf("list spoke seed bindings: %v", err)
	}
	if err := compareSources(b.sources, current, b.isTestRole); err != nil {
		t.Fatal(err)
	}
}

func compareSources(before, after map[string]sourceBinding, allowedExtra func(role string) bool) error {
	var problems []string
	for name, want := range before {
		got, ok := after[name]
		switch {
		case !ok:
			problems = append(problems, "source binding "+name+" was removed")
		case got.uid != want.uid:
			problems = append(problems, "source binding "+name+" was recreated")
		case got.roleRef != want.roleRef || !reflect.DeepEqual(got.subjects, want.subjects):
			problems = append(problems, "source binding "+name+" was modified")
		}
	}
	for name, got := range after {
		if _, ok := before[name]; !ok && !allowedExtra(got.roleRef.Name) {
			problems = append(problems, fmt.Sprintf("unexpected seed binding %s for role %s", name, got.roleRef.Name))
		}
	}
	if len(problems) > 0 {
		sort.Strings(problems)
		return fmt.Errorf("spoke seed bindings changed: %v", problems)
	}
	return nil
}

// cleanup restores spec.agentRBAC, waits for the hub to remove the test role
// seed bindings, then deletes the test-owned ClusterRoles
func (b *baseline) cleanup(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), baselineTimeout)
	defer cancel()
	if err := b.restore(ctx); err != nil {
		t.Errorf("restore SpokeCluster/%s spec.agentRBAC (inspect it manually): %v", b.clusters.name, err)
		return
	}
	err := wait.PollUntilContextTimeout(ctx, pollInterval, baselineTimeout, true, func(ctx context.Context) (bool, error) {
		current, err := seedBindings(ctx, b.clusters.spoke)
		if err != nil {
			return false, err
		}
		for _, source := range current {
			if b.isTestRole(source.roleRef.Name) {
				return false, nil
			}
		}
		return true, nil
	})
	if err != nil {
		t.Errorf("hub seed bindings for test roles remain after restoring SpokeCluster/%s: %v", b.clusters.name, err)
	}
	for _, role := range b.roles {
		if role.UID == "" {
			continue // never created by this test
		}
		deleteOwned(t, b.clusters.spoke, role, deleteTimeout)
	}
	if b.probe != nil && b.probe.UID != "" {
		deleteOwned(t, b.clusters.spoke, b.probe, deleteTimeout)
	}
	if err := b.sourcesRestored(ctx); err != nil {
		t.Error(err)
	}
}

func (b *baseline) restore(ctx context.Context) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := b.spokeCluster()
		if err := b.clusters.hub.Get(ctx, client.ObjectKeyFromObject(current), current); err != nil {
			return err
		}
		got, found, err := unstructured.NestedFieldCopy(current.Object, "spec", "agentRBAC")
		if err != nil {
			return err
		}
		if found == b.originalFound && (!found || reflect.DeepEqual(got, b.original)) {
			return nil
		}
		patched := current.DeepCopy()
		if b.originalFound {
			if err := unstructured.SetNestedField(patched.Object, b.original, "spec", "agentRBAC"); err != nil {
				return err
			}
		} else {
			unstructured.RemoveNestedField(patched.Object, "spec", "agentRBAC")
		}
		return b.clusters.hub.Patch(ctx, patched, client.MergeFromWithOptions(current, client.MergeFromWithOptimisticLock{}))
	})
}

// sourcesRestored confirms the spoke seed bindings match the pre-test snapshot
func (b *baseline) sourcesRestored(ctx context.Context) error {
	current, err := seedBindings(ctx, b.clusters.spoke)
	if err != nil {
		return fmt.Errorf("list spoke seed bindings after cleanup: %w", err)
	}
	if err := compareSources(b.sources, current, func(string) bool { return false }); err != nil {
		return fmt.Errorf("after cleanup: %w", err)
	}
	for _, role := range b.roles {
		err := b.clusters.spoke.Get(ctx, client.ObjectKeyFromObject(role), &rbacv1.ClusterRole{})
		if role.UID != "" && !apierrors.IsNotFound(err) {
			return errors.Join(fmt.Errorf("test ClusterRole %s remains after cleanup", role.Name), err)
		}
	}
	if b.probe != nil && b.probe.UID != "" {
		err := b.clusters.spoke.Get(ctx, client.ObjectKeyFromObject(b.probe), &apiextensionsv1.CustomResourceDefinition{})
		if !apierrors.IsNotFound(err) {
			return errors.Join(fmt.Errorf("test CRD %s remains after cleanup", b.probe.Name), err)
		}
	}
	return nil
}
