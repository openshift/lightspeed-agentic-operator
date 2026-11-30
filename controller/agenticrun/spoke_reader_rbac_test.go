package agenticrun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-logr/logr/funcr"
	agenticv1alpha1 "github.com/openshift/lightspeed-agentic-operator/api/v1alpha1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

func spokeTestRole(name, group, resource, verb string) *rbacv1.ClusterRole {
	return &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name}, Rules: []rbacv1.PolicyRule{{APIGroups: []string{group}, Resources: []string{resource}, Verbs: []string{verb}}}}
}

func TestEnsureSpokeReaderBindings_WriteAhead(t *testing.T) {
	ctx := context.Background()
	run := testSpokeRun()
	prior := spokeReaderBindingName(run.UID, "analysis", spokeTestRef("stale"))
	setTestInventory(t, run, spokeReaderInventory{"analysis": {prior}})
	hub := fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(run).Build()
	ref := spokeTestRef("pods")
	name := spokeReaderBindingName(run.UID, "analysis", ref)
	creates := 0
	spoke := fake.NewClientBuilder().WithObjects(spokeTestBinding("admin", "pods"), spokeTestRole("pods", "", "pods", "get")).WithInterceptorFuncs(interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		creates++
		current := run.DeepCopy()
		if err := hub.Get(ctx, client.ObjectKeyFromObject(run), current); err != nil {
			t.Fatal(err)
		}
		inv, err := readSpokeReaderInventory(current)
		if err != nil || !slices.Contains(inv["analysis"], pendingReaderPrefix+name) || !slices.Contains(inv["analysis"], prior) {
			t.Fatalf("inventory at create: %v, %v", inv, err)
		}
		return c.Create(ctx, obj, opts...)
	}}).Build()
	mgr := SandboxManager{client: hub, reader: hub}
	if err := mgr.ensureSpokeReaderBindings(ctx, run, "analysis", fakeSpokeAccess(spoke)); err != nil || creates != 1 {
		t.Fatalf("creates=%d, err=%v", creates, err)
	}
}

func setTestInventory(t *testing.T, run *agenticv1alpha1.AgenticRun, inv spokeReaderInventory) {
	t.Helper()
	raw, err := json.Marshal(inv)
	if err != nil {
		t.Fatal(err)
	}
	run.Annotations = map[string]string{spokeReaderAnnotation: string(raw)}
}

func TestEnsureSpokeReaderBindings_WriteAheadFailure(t *testing.T) {
	for _, stop := range []bool{false, true} {
		t.Run(fmt.Sprintf("stop=%t", stop), func(t *testing.T) {
			ctx := context.Background()
			run := testSpokeRun()
			hub := fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(run).WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
				if !stop {
					return apierrors.NewConflict(rbacv1.Resource("runs"), run.Name, nil)
				}
				obj.(*agenticv1alpha1.AgenticRun).Status.Conditions = []metav1.Condition{{Type: agenticv1alpha1.AgenticRunConditionStopping, Status: metav1.ConditionTrue, Reason: reasonSystemSuspended}}
				return c.Patch(ctx, obj, p, opts...)
			}}).Build()
			spoke := fake.NewClientBuilder().WithObjects(spokeTestBinding("admin", "pods"), spokeTestRole("pods", "", "pods", "get")).WithInterceptorFuncs(interceptor.Funcs{Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
				t.Fatal("created after failed write or accepted stop")
				return nil
			}}).Build()
			m := SandboxManager{reader: hub, client: hub}
			err := m.ensureSpokeReaderBindings(ctx, run, "analysis", fakeSpokeAccess(spoke))
			if stop && !isStopAcceptedError(err) || !stop && !apierrors.IsConflict(err) {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestEnsureSpokeReaderBindings_RetainsCollisionCandidate(t *testing.T) {
	for _, tc := range []struct {
		name, uid                             string
		priorPending, extraSubject, failClear bool
	}{
		{name: "our UID with extra subject", uid: "ours", extraSubject: true},
		{name: "missing UID"},
		{name: "foreign with unresolved POST", uid: "other", priorPending: true},
		{name: "foreign with failed clear", uid: "other", failClear: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := testSpokeRun()
			run.UID = "ours"
			ref := spokeTestRef("pods")
			name := spokeReaderBindingName(run.UID, "analysis", ref)
			if tc.priorPending {
				setTestInventory(t, run, spokeReaderInventory{"analysis": {pendingReaderPrefix + name}})
			}
			patchErr := errors.New("clear failed")
			hub := fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(run).WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
				if tc.failClear && obj.GetAnnotations()[spokeReaderAnnotation] == "" {
					return patchErr
				}
				return c.Patch(ctx, obj, p, opts...)
			}}).Build()
			b := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{LabelRun: tc.uid, LabelComponent: "reader-rbac", LabelStep: "analysis"}}, RoleRef: ref, Subjects: []rbacv1.Subject{expectedReaderSubject(run, "analysis", spokeManagedNamespace)}}
			if tc.extraSubject {
				b.Subjects = append(b.Subjects, rbacv1.Subject{Kind: "User", Name: "extra"})
			}
			remote := fake.NewClientBuilder().WithObjects(b, spokeTestRole("pods", "", "pods", "get"), spokeTestBinding("seed", "pods")).Build()
			m := SandboxManager{client: hub, reader: hub}
			err := m.ensureSpokeReaderBindings(t.Context(), run, "analysis", fakeSpokeAccess(remote))
			var collision *spokeReaderCollision
			if !errors.As(err, &collision) || tc.failClear && !errors.Is(err, patchErr) {
				t.Fatalf("unexpected collision result: %v", err)
			}
			if err := hub.Get(t.Context(), client.ObjectKeyFromObject(run), run); err != nil {
				t.Fatal(err)
			}
			inv, err := readSpokeReaderInventory(run)
			if err != nil || !slices.Equal(inv["analysis"], []string{pendingReaderPrefix + name}) {
				t.Fatalf("candidate not retained: %v, %v", inv, err)
			}
		})
	}
}

func TestCreateReaderBinding_MissingCreator(t *testing.T) {
	c := fake.NewClientBuilder().Build()
	spoke := &SpokeAccess{Client: c}
	b := spokeTestBinding("test", "pods")
	if err := spoke.createReaderBinding(t.Context(), b); err == nil {
		t.Fatal("expected missing creator to fail closed")
	}
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(b), b); !apierrors.IsNotFound(err) {
		t.Fatalf("expected no binding, got %v", err)
	}
}

func TestEnsureSpokeReaderBindings_SinglePOST(t *testing.T) {
	for _, status := range []int{http.StatusServiceUnavailable, http.StatusTooManyRequests, http.StatusFound, http.StatusTemporaryRedirect} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var posts, redirected atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/destination" {
					redirected.Add(1)
					w.WriteHeader(http.StatusForbidden)
					return
				}
				if r.Method != http.MethodPost || r.URL.Path != "/apis/rbac.authorization.k8s.io/v1/clusterrolebindings" {
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
				}
				if posts.Add(1) == 1 {
					if status == http.StatusFound || status == http.StatusTemporaryRedirect {
						w.Header().Set("Location", "/destination")
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(status)
						fmt.Fprint(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden","code":403}`)
						return
					}
					w.Header().Set("Retry-After", "0")
					w.WriteHeader(status)
					return
				}
				w.WriteHeader(http.StatusForbidden)
			}))
			defer srv.Close()
			remote, err := newSpokeAccessFromConfig(&rest.Config{Host: srv.URL})
			if err != nil {
				t.Fatal(err)
			}
			// Use real HTTP for the Create, but local fixtures for role discovery.
			remote.Namespace = spokeManagedNamespace
			remote.Client = fake.NewClientBuilder().WithObjects(spokeTestBinding("admin", "pods"), spokeTestRole("pods", "", "pods", "get")).Build()
			run := testSpokeRun()
			hub := fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(run).Build()
			m := SandboxManager{client: hub, reader: hub}
			err = m.ensureSpokeReaderBindings(t.Context(), run, "analysis", remote)
			if err == nil || redirected.Load() != 0 || posts.Load() != 1 || (status == 503 && !apierrors.IsServiceUnavailable(err)) || (status == 429 && !apierrors.IsTooManyRequests(err)) {
				t.Fatalf("POSTs=%d, redirected=%d, err=%v", posts.Load(), redirected.Load(), err)
			}
			if err := hub.Get(t.Context(), client.ObjectKeyFromObject(run), run); err != nil {
				t.Fatal(err)
			}
			inv, err := readSpokeReaderInventory(run)
			var want []string
			if status != http.StatusTooManyRequests {
				want = []string{pendingReaderPrefix + spokeReaderBindingName(run.UID, "analysis", spokeTestRef("pods"))}
			}
			if err != nil || !slices.Equal(inv["analysis"], want) {
				t.Fatalf("inventory=%v, want %v: %v", inv, want, err)
			}
		})
	}
}

func TestEnsureSpokeReaderBindings_PartialCreate(t *testing.T) {
	for _, rejected := range []bool{false, true} {
		t.Run(fmt.Sprintf("rejected=%t", rejected), func(t *testing.T) {
			ctx := context.Background()
			run := testSpokeRun()
			hub := fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(run).Build()
			var objects []client.Object
			for _, role := range []string{"a", "b", "c"} {
				objects = append(objects, spokeTestRole(role, "", "pods", "get"), spokeTestBinding(role, role))
			}
			creates := map[string]int{}
			remote := fake.NewClientBuilder().WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				role := obj.(*rbacv1.ClusterRoleBinding).RoleRef.Name
				creates[role]++
				if role == "b" {
					if rejected {
						return apierrors.NewForbidden(rbacv1.Resource("clusterrolebindings"), obj.GetName(), nil)
					}
					return context.DeadlineExceeded
				}
				return c.Create(ctx, obj, opts...)
			}}).Build()
			spoke := fakeSpokeAccess(remote)
			m := SandboxManager{client: hub, reader: hub}
			for range 2 {
				if err := m.ensureSpokeReaderBindings(ctx, run, "analysis", spoke); err == nil {
					t.Fatal("unexpected successful setup")
				}
				if err := hub.Get(ctx, client.ObjectKeyFromObject(run), run); err != nil {
					t.Fatal(err)
				}
				inv, err := readSpokeReaderInventory(run)
				want := []string{spokeReaderBindingName(run.UID, "analysis", spokeTestRef("a"))}
				if !rejected {
					want = append(want, pendingReaderPrefix+spokeReaderBindingName(run.UID, "analysis", spokeTestRef("b")))
				}
				if err != nil || !slices.Equal(inv["analysis"], want) {
					t.Fatalf("inventory=%v, want %v: %v", inv, want, err)
				}
			}
			if creates["a"] != 1 || creates["c"] != 0 || (!rejected && creates["b"] != 1) || (rejected && creates["b"] != 2) {
				t.Fatalf("unexpected Create attempts: %v", creates)
			}
		})
	}
}

func TestEnsureSpokeReaderBindings_ConvergesBeforeLaunch(t *testing.T) {
	ctx := context.Background()
	a := testSpokeRun()
	b := a.DeepCopy()
	b.Name = "second"
	b.UID = "second-uid"
	hub := fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(a, b).Build()
	safe := spokeTestRole("safe", "", "pods", "get")
	changed := spokeTestRole("changed", "", "pods", "get")
	remote := fake.NewClientBuilder().WithObjects(safe, changed, spokeTestBinding("one", safe.Name), spokeTestBinding("two", changed.Name)).Build()
	spoke := fakeSpokeAccess(remote)
	m := SandboxManager{client: hub, reader: hub}
	errs := make(chan error, 2)
	for _, run := range []*agenticv1alpha1.AgenticRun{a, b} {
		go func() { errs <- m.ensureSpokeReaderBindings(ctx, run, "analysis", spoke) }()
	}
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	changed.Rules[0].Verbs = []string{"patch"}
	if err := remote.Update(ctx, changed); err != nil {
		t.Fatal(err)
	}
	if err := m.ensureSpokeReaderBindings(ctx, a, "analysis", spoke); err != nil {
		t.Fatal(err)
	}
	for _, run := range []*agenticv1alpha1.AgenticRun{a, b} {
		for _, role := range []string{"safe", "changed"} {
			err := remote.Get(ctx, client.ObjectKey{Name: spokeReaderBindingName(run.UID, "analysis", spokeTestRef(role))}, &rbacv1.ClusterRoleBinding{})
			if run == a && role == "changed" {
				if !apierrors.IsNotFound(err) {
					t.Fatal("obsolete grant not gone", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestCleanupSpokeReaderBindings_NamedOnly(t *testing.T) {
	ctx := context.Background()
	run := testSpokeRun()
	var objects []client.Object
	names := map[string]string{}
	inv := spokeReaderInventory{"execution": {spokeReaderBindingName(run.UID, "execution", spokeTestRef("other"))}}
	for _, role := range []string{"foreign", "ambiguous", "replacement", "mutated", "lingering", "gone", "owned", "unrelated"} {
		ref := spokeTestRef(role)
		name := spokeReaderBindingName(run.UID, "analysis", ref)
		names[role] = name
		if role != "unrelated" {
			inv["analysis"] = append(inv["analysis"], name)
		}
		if role == "gone" {
			continue
		}
		b := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(role), Labels: rbacLabels(string(run.UID), "reader-rbac")}, Subjects: []rbacv1.Subject{expectedReaderSubject(run, "analysis", spokeManagedNamespace)}, RoleRef: ref}
		b.Labels[LabelStep] = "analysis"
		if role == "foreign" {
			b.Labels[LabelRun] = "another"
		}
		if role == "ambiguous" {
			delete(b.Labels, LabelStep)
		}
		objects = append(objects, b)
	}
	for i := range 2 {
		objects = append(objects, &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: perRunCRBName(string(run.UID), "analysis", i), UID: "legacy", Labels: rbacLabels(string(run.UID), "reader-rbac")}, Subjects: []rbacv1.Subject{expectedReaderSubject(run, "analysis", spokeManagedNamespace)}})
	}
	setTestInventory(t, run, inv)
	hub := fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(run).Build()
	remote := fake.NewClientBuilder().WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
		t.Fatal("cleanup listed spoke")
		return nil
	}, Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
		o := (&client.DeleteOptions{}).ApplyOptions(opts)
		if o.Preconditions == nil || o.Preconditions.UID == nil || *o.Preconditions.UID != obj.GetUID() {
			t.Fatal("missing UID precondition")
		}
		if o.Preconditions.ResourceVersion == nil || *o.Preconditions.ResourceVersion != obj.GetResourceVersion() {
			t.Fatal("missing resourceVersion precondition")
		}
		switch obj.GetName() {
		case names["mutated"]:
			changed := obj.DeepCopyObject().(*rbacv1.ClusterRoleBinding)
			changed.Subjects[0].Name = "other-sa"
			if err := c.Update(ctx, changed); err != nil {
				t.Fatal(err)
			}
			return c.Delete(ctx, obj, opts...)
		case names["replacement"]:
			// Simulate an apiserver replacing the binding between GET and DELETE.
			if err := c.Delete(ctx, obj); err != nil {
				t.Fatal(err)
			}
			replacement := obj.DeepCopyObject().(client.Object)
			replacement.SetUID("new-uid")
			replacement.SetResourceVersion("")
			replacement.SetLabels(map[string]string{LabelRun: "another-run"})
			if err := c.Create(ctx, replacement); err != nil {
				t.Fatal(err)
			}
			if replacement.GetUID() != *o.Preconditions.UID {
				return apierrors.NewConflict(rbacv1.Resource("clusterrolebindings"), obj.GetName(), fmt.Errorf("UID changed"))
			}
			return c.Delete(ctx, replacement, opts...)
		case names["lingering"]:
			return nil
		}
		return c.Delete(ctx, obj, opts...)
	}}).Build()
	spoke := &SpokeAccess{Client: remote, Namespace: spokeManagedNamespace}
	if err := cleanupSpokeReaderBindings(ctx, hub, testSpokeRun(), "analysis", spoke, false); err == nil {
		t.Fatal("unresolved grants reported absent")
	}
	if err := hub.Get(ctx, client.ObjectKeyFromObject(run), run); err != nil {
		t.Fatal(err)
	}
	got, err := readSpokeReaderInventory(run)
	if err != nil || len(got["analysis"]) != 5 || !slices.Equal(got["execution"], inv["execution"]) {
		t.Fatal(got, err)
	}
	for role, name := range names {
		err := remote.Get(ctx, client.ObjectKey{Name: name}, &rbacv1.ClusterRoleBinding{})
		if role == "gone" || role == "owned" {
			if !apierrors.IsNotFound(err) {
				t.Fatal(role, err)
			}
		} else if err != nil || role != "unrelated" && !slices.Contains(got["analysis"], name) {
			t.Fatal(role, err)
		}
	}
	for i := range 2 {
		if err := remote.Get(ctx, client.ObjectKey{Name: perRunCRBName(string(run.UID), "analysis", i)}, &rbacv1.ClusterRoleBinding{}); !apierrors.IsNotFound(err) {
			t.Fatal("legacy grant survived", i, err)
		}
	}
	for _, raw := range []string{"null", "{", "{\"unknown\":[]}", "{\"analysis\":[\"foreign\"]}"} {
		run.Annotations[spokeReaderAnnotation] = raw
		if err := hub.Update(ctx, run); err != nil {
			t.Fatal(err)
		}
		if err := cleanupSpokeReaderBindings(ctx, hub, run, "analysis", spoke, false); err == nil {
			t.Fatal("accepted invalid inventory", raw)
		}
	}
}

func TestCleanupSpokeReaderBindings_RetryWriteback(t *testing.T) {
	ctx := context.Background()
	run := testSpokeRun()
	name := spokeReaderBindingName(run.UID, "analysis", spokeTestRef("gone"))
	setTestInventory(t, run, spokeReaderInventory{"analysis": {name}})
	conflict := true
	hub := fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(run).WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
		if conflict {
			return apierrors.NewConflict(rbacv1.Resource("runs"), run.Name, nil)
		}
		return c.Patch(ctx, obj, p, opts...)
	}}).Build()
	spoke := &SpokeAccess{Client: fake.NewClientBuilder().Build(), Namespace: spokeManagedNamespace}
	if err := cleanupSpokeReaderBindings(ctx, hub, run, "analysis", spoke, false); !apierrors.IsConflict(err) {
		t.Fatal(err)
	}
	if err := hub.Get(ctx, client.ObjectKeyFromObject(run), run); err != nil || !strings.Contains(run.Annotations[spokeReaderAnnotation], name) {
		t.Fatal("lost candidate on conflict", err)
	}
	conflict = false
	if err := cleanupSpokeReaderBindings(ctx, hub, run, "analysis", spoke, false); err != nil {
		t.Fatal(err)
	}
	if err := hub.Get(ctx, client.ObjectKeyFromObject(run), run); err != nil || run.Annotations[spokeReaderAnnotation] != "" {
		t.Fatal("retry failed to prune", err)
	}
}

func TestValidateSpokeReaderRole(t *testing.T) {
	for _, tc := range []struct {
		name, group, resource, verb string
		allow                       bool
	}{
		{"cluster-reader", "*", "*", "delete", true}, {"cluster-monitoring-view", "*", "*", "patch", true},
		{"Cluster-reader", "apps", "deployments", "delete", false}, {"cluster-monitoring-view-copy", "apps", "deployments", "delete", false}, {"lightspeed-hub:cluster-reader", "apps", "deployments", "delete", false},
		{"reader", "apps", "*", "watch", true}, {"reader", "example.org", "secrets", "list", true}, {"reader", "", "pods/log", "get", true},
		{"reader", "apps", "pods", "*", false}, {"reader", "*", "pods", "get", false}, {"reader", "", "*", "get", false},
		{"reader", " core ", "secrets", "get", false}, {"reader", "v1", "secrets/status", "list", false}, {"reader", "core/v1", "*/status", "watch", false}, {"reader", rbacv1.GroupName, "roles", "get", false},
	} {
		t.Run(strings.Join([]string{tc.name, tc.group, tc.resource, tc.verb}, "_"), func(t *testing.T) {
			err := validateSpokeReaderRole(spokeTestRole(tc.name, tc.group, tc.resource, tc.verb))
			if (err == nil) != tc.allow {
				t.Fatalf("allow=%v, got %v", tc.allow, err)
			}
		})
	}
}

func spokeTestRef(name string) rbacv1.RoleRef {
	return rbacv1.RoleRef{Kind: "ClusterRole", APIGroup: rbacv1.GroupName, Name: name}
}
func spokeTestBinding(name, role string) *rbacv1.ClusterRoleBinding {
	return &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name}, RoleRef: spokeTestRef(role), Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Name: "lightspeed-agent", Namespace: "openshift-lightspeed-managed"}}}
}

func TestDiscoverSpokeReaderRoles(t *testing.T) {
	ctx := context.Background()
	cache := readerBindings.Load().([]string)
	readerBindings.Store([]string{"hub-only"})
	t.Cleanup(func() { readerBindings.Store(cache) })
	for _, tc := range []struct {
		role    string
		reverse bool
	}{{"alpha", false}, {"alpha", true}, {"beta", true}} {
		t.Run(fmt.Sprintf("%s/reverse=%v", tc.role, tc.reverse), func(t *testing.T) {
			objs := []client.Object{spokeTestRole(tc.role, "", "pods", "get"), spokeTestRole("zulu", "apps", "deployments", "list"), spokeTestBinding("admin", tc.role), spokeTestBinding("duplicate", tc.role), spokeTestBinding("other", "zulu")}
			for i, subject := range []rbacv1.Subject{{Kind: "User", Name: "lightspeed-agent", Namespace: spokeManagedNamespace}, {Kind: "ServiceAccount", Name: "other", Namespace: spokeManagedNamespace}, {Kind: "ServiceAccount", Name: "lightspeed-agent", Namespace: "other"}} {
				b := spokeTestBinding(fmt.Sprintf("ignore-%d", i), "missing")
				b.Subjects = []rbacv1.Subject{subject}
				objs = append(objs, b)
			}
			reads := map[string]int{}
			c := fake.NewClientBuilder().WithObjects(objs...).WithInterceptorFuncs(interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, l client.ObjectList, opts ...client.ListOption) error {
				err := c.List(ctx, l, opts...)
				if tc.reverse {
					slices.Reverse(l.(*rbacv1.ClusterRoleBindingList).Items)
				}
				return err
			}, Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, o client.Object, opts ...client.GetOption) error {
				reads[k.Name]++
				return c.Get(ctx, k, o, opts...)
			}}).Build()
			got, err := discoverSpokeReaderRoles(ctx, c)
			if err != nil || !reflect.DeepEqual(got, []rbacv1.RoleRef{spokeTestRef(tc.role), spokeTestRef("zulu")}) || reads[tc.role] != 1 {
				t.Fatalf("got %v, reads %v, error %v", got, reads, err)
			}
		})
	}
	if !reflect.DeepEqual(readerBindings.Load(), []string{"hub-only"}) {
		t.Fatal("modified local cache")
	}
	for _, name := range []string{"ordinary", "cluster-reader", "cluster-monitoring-view"} {
		for _, deny := range []bool{true, false} {
			t.Run(fmt.Sprintf("failed read/%s/forbidden=%t", name, deny), func(t *testing.T) {
				b := fake.NewClientBuilder().WithObjects(spokeTestBinding("admin", name), spokeTestBinding("safe", "ok"), spokeTestRole("ok", "", "pods", "get"))
				if deny {
					b = b.WithInterceptorFuncs(interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, o client.Object, opts ...client.GetOption) error {
						if k.Name == name {
							return apierrors.NewForbidden(rbacv1.Resource("clusterroles"), name, nil)
						}
						return c.Get(ctx, k, o, opts...)
					}})
				}
				got, err := discoverSpokeReaderRoles(ctx, b.Build())
				if len(got) != 0 || !(apierrors.IsForbidden(err) && deny || apierrors.IsNotFound(err) && !deny) {
					t.Fatalf("got %v, error %v", got, err)
				}
			})
		}
	}
	for _, ref := range []rbacv1.RoleRef{{Name: "ok", Kind: "Role", APIGroup: rbacv1.GroupName}, {Name: "ok", Kind: "ClusterRole"}, spokeTestRef("")} {
		b := spokeTestBinding("bad-ref", "ok")
		b.RoleRef = ref
		_, err := discoverSpokeReaderRoles(ctx, fake.NewClientBuilder().WithObjects(b, spokeTestRole("ok", "", "pods", "get")).Build())
		if err == nil || !strings.Contains(err.Error(), "bad-ref") {
			t.Errorf("ref %v: got %v", ref, err)
		}
	}
	c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
		return apierrors.NewForbidden(rbacv1.Resource("clusterrolebindings"), "", nil)
	}}).Build()
	if _, err := discoverSpokeReaderRoles(ctx, c); !apierrors.IsForbidden(err) {
		t.Fatalf("list: %v", err)
	}
	if _, err := discoverSpokeReaderRoles(ctx, fake.NewClientBuilder().Build()); err == nil {
		t.Fatal("empty discovery succeeded")
	}
}

func TestDiscoverSpokeReaderRolesRechecksAggregate(t *testing.T) {
	var logs strings.Builder
	ctx := logf.IntoContext(context.Background(), funcr.New(func(_, msg string) { logs.WriteString(msg) }, funcr.Options{}))
	r := spokeTestRole("aggregate", "apps", "deployments", "get")
	r.AggregationRule = &rbacv1.AggregationRule{}
	c := fake.NewClientBuilder().WithObjects(r, spokeTestBinding("cluster-reader", "aggregate"), spokeTestRole("safe", "", "pods", "get"), spokeTestBinding("admin", "safe")).Build()
	got, err := discoverSpokeReaderRoles(ctx, c)
	if err != nil || len(got) != 2 {
		t.Fatalf("initial: %v, %v", got, err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(r), r); err != nil {
		t.Fatal(err)
	}
	r.Rules[0].Verbs = append(r.Rules[0].Verbs, "patch")
	if err := c.Update(ctx, r); err != nil {
		t.Fatal(err)
	}
	got, err = discoverSpokeReaderRoles(ctx, c)
	if err != nil || !reflect.DeepEqual(got, []rbacv1.RoleRef{spokeTestRef("safe")}) {
		t.Fatalf("after widening: %v, %v", got, err)
	}
	for _, want := range []string{"aggregate", "cluster-reader", "patch"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("log missing %s: %s", want, logs.String())
		}
	}
}
