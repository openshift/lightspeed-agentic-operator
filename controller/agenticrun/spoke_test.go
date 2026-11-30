package agenticrun

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	agenticv1alpha1 "github.com/openshift/lightspeed-agentic-operator/api/v1alpha1"
)

const testOperatorNS = "openshift-lightspeed"

// fakeNewSpokeAccess replaces newSpokeAccessFromConfig in tests so no real
// cluster connection is attempted. Returns a fresh fake client each time.
func fakeNewSpokeAccess(cfg *rest.Config) (*SpokeAccess, error) {
	return fakeSpokeAccess(fake.NewClientBuilder().WithScheme(testScheme()).Build()), nil
}

func fakeSpokeAccess(c client.Client) *SpokeAccess {
	return &SpokeAccess{Client: c, Namespace: spokeManagedNamespace, CreateReaderBindingOnce: func(ctx context.Context, b *rbacv1.ClusterRoleBinding) error {
		return c.Create(ctx, b)
	}}
}

func TestSpokeAccessForRun_EmptyTargetCluster(t *testing.T) {
	run := &agenticv1alpha1.AgenticRun{
		Spec: agenticv1alpha1.AgenticRunSpec{},
	}
	hubClient := fake.NewClientBuilder().WithScheme(testScheme()).Build()

	sa, err := spokeAccessForRun(context.Background(), hubClient, run, testOperatorNS)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if sa != nil {
		t.Fatal("expected nil SpokeAccess for empty targetCluster")
	}
}

func TestSpokeAccessForRun_SecretExists(t *testing.T) {
	orig := newSpokeAccessFromConfig
	newSpokeAccessFromConfig = fakeNewSpokeAccess
	t.Cleanup(func() { newSpokeAccessFromConfig = orig })

	kubeconfig := []byte(`
apiVersion: v1
kind: Config
clusters:
- cluster:
    server: https://api.spoke.example.com:6443
  name: spoke
contexts:
- context:
    cluster: spoke
    user: spoke-user
  name: spoke
current-context: spoke
users:
- name: spoke-user
  user:
    token: test-token
`)

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "spoke-kubeconfig-test-spoke",
			Namespace: testOperatorNS,
		},
		Data: map[string][]byte{
			kubeconfigKey: kubeconfig,
		},
	}

	hubClient := fake.NewClientBuilder().
		WithScheme(testScheme()).
		WithObjects(secret).
		Build()

	run := &agenticv1alpha1.AgenticRun{
		Spec: agenticv1alpha1.AgenticRunSpec{
			TargetCluster: "test-spoke",
		},
	}

	sa, err := spokeAccessForRun(context.Background(), hubClient, run, testOperatorNS)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if sa == nil {
		t.Fatal("expected non-nil SpokeAccess")
	}
	if sa.Namespace != spokeManagedNamespace {
		t.Errorf("namespace = %q, want %q", sa.Namespace, spokeManagedNamespace)
	}
	if sa.Client == nil {
		t.Error("expected non-nil spoke client")
	}
	if sa.Config == nil {
		t.Error("expected non-nil rest.Config")
	}
	if sa.Config.Timeout != spokeDialTimeout {
		t.Errorf("timeout = %v, want %v", sa.Config.Timeout, spokeDialTimeout)
	}
}

func TestSpokeAccessForRun_SecretMissing(t *testing.T) {
	hubClient := fake.NewClientBuilder().WithScheme(testScheme()).Build()

	run := &agenticv1alpha1.AgenticRun{
		Spec: agenticv1alpha1.AgenticRunSpec{
			TargetCluster: "nonexistent",
		},
	}

	sa, err := spokeAccessForRun(context.Background(), hubClient, run, testOperatorNS)
	if err == nil {
		t.Fatal("expected error for missing Secret")
	}
	if sa != nil {
		t.Fatal("expected nil SpokeAccess on error")
	}

	// Error message should include the Secret name for debugging.
	want := "spoke-kubeconfig-nonexistent"
	if got := err.Error(); !contains(got, want) {
		t.Errorf("error = %q, want it to contain %q", got, want)
	}
}

func TestReleaseSandboxes_SpokeAccessFailure(t *testing.T) {
	tests := []struct {
		name          string
		deleting      bool
		invalidSecret bool
		wantErr       bool
	}{
		{name: "missing Secret during deletion", deleting: true},
		{name: "missing Secret before deletion", wantErr: true},
		{name: "invalid Secret during deletion", deleting: true, invalidSecret: true, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			run := testSandboxAgenticRun()
			run.Spec.TargetCluster = "test-spoke"
			run.Status.Steps.Analysis.Sandbox.ClaimName = "ls-analysis-test"
			if tt.deleting {
				now := metav1.Now()
				run.DeletionTimestamp = &now
			}

			sandbox := &mockSandboxProvider{}
			caller := newTestSandboxAgentCaller(sandbox)
			if tt.invalidSecret {
				secret := &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "spoke-kubeconfig-test-spoke",
						Namespace: "test-ns",
					},
					Data: map[string][]byte{kubeconfigKey: []byte("not valid yaml {{{")},
				}
				if err := caller.K8sClient.Create(context.Background(), secret); err != nil {
					t.Fatalf("create Secret: %v", err)
				}
			}

			var logs strings.Builder
			ctx := logf.IntoContext(context.Background(), funcr.New(func(_, msg string) { logs.WriteString(msg) }, funcr.Options{}))
			err := caller.ReleaseSandboxes(ctx, run, false)
			if tt.deleting && !tt.wantErr {
				for _, want := range []string{"spoke grants may remain", run.Name, run.Spec.TargetCluster} {
					if !strings.Contains(logs.String(), want) {
						t.Errorf("missing %q in log %s", want, logs.String())
					}
				}
			}
			if (err != nil) != tt.wantErr {
				t.Fatalf("ReleaseSandboxes() error = %v, wantErr %v", err, tt.wantErr)
			}
			if sandbox.releaseCalls != 1 {
				t.Errorf("Release calls = %d, want 1", sandbox.releaseCalls)
			}
		})
	}
}

// recoveryFixture seeds both generations of reader grants without sandbox refs.
func recoveryFixture(t *testing.T, run *agenticv1alpha1.AgenticRun, inventory bool) (client.WithWatch, []*rbacv1.ClusterRoleBinding) {
	t.Helper()
	run.UID = "reader-test"
	run.Spec.TargetCluster = "test-spoke"
	inv := spokeReaderInventory{}
	var bindings []*rbacv1.ClusterRoleBinding
	var objects []client.Object
	for _, step := range []string{"analysis", "execution", "verification", "escalation"} {
		ref := spokeTestRef("role")
		names := []string{perRunCRBName(string(run.UID), step, 1)}
		if inventory {
			name := spokeReaderBindingName(run.UID, step, ref)
			inv[step] = []string{name}
			names = append(names, name)
		}
		for i, name := range names {
			b := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name), Labels: rbacLabels(string(run.UID), "reader-rbac")}, RoleRef: ref, Subjects: []rbacv1.Subject{expectedReaderSubject(run, step, spokeManagedNamespace)}}
			if i > 0 {
				b.Labels[LabelStep] = step
			}
			bindings = append(bindings, b)
			objects = append(objects, b)
		}
	}
	if inventory {
		setTestInventory(t, run, inv)
	}
	return fake.NewClientBuilder().WithObjects(objects...).Build(), bindings
}

func installRecoverySpoke(t *testing.T, r *AgenticRunReconciler, remote client.Client) {
	t.Helper()
	secret := testSpokeKubeconfigSecret()
	secret.Namespace = r.Namespace
	if err := r.Create(context.Background(), secret); err != nil {
		t.Fatal(err)
	}
	orig := newSpokeAccessFromConfig
	newSpokeAccessFromConfig = func(*rest.Config) (*SpokeAccess, error) { return fakeSpokeAccess(remote), nil }
	t.Cleanup(func() { newSpokeAccessFromConfig = orig })
}

func assertReaderGrantsGone(t *testing.T, remote client.Client, bindings []*rbacv1.ClusterRoleBinding) {
	t.Helper()
	for _, b := range bindings {
		if err := remote.Get(context.Background(), client.ObjectKeyFromObject(b), &rbacv1.ClusterRoleBinding{}); !apierrors.IsNotFound(err) {
			t.Fatalf("binding %s not confirmed absent: %v", b.Name, err)
		}
	}
}

func TestTerminalExecutionCleanupReport(t *testing.T) {
	for _, scenario := range []string{"recover", "expire", "api-errors"} {
		t.Run(scenario, func(t *testing.T) {
			run := terminalTestRun()
			remote, _ := recoveryFixture(t, run, false)
			run.Annotations = map[string]string{rbacNamespacesAnnotation: "first,second"}
			uid := string(run.UID)
			owned := spokeLabels(uid, run.Name, run.Spec.TargetCluster, "execution-rbac")
			role := metav1.ObjectMeta{Name: executionRoleName(uid), Namespace: "first", Labels: owned}
			second := role
			second.Namespace = "second"
			cluster := metav1.ObjectMeta{Name: clusterRoleName(uid), Labels: owned}
			binding := &rbacv1.RoleBinding{ObjectMeta: role}
			binding.Labels = nil
			others := []client.Object{&rbacv1.Role{ObjectMeta: role}, &rbacv1.RoleBinding{ObjectMeta: second}, &rbacv1.Role{ObjectMeta: second}, &rbacv1.ClusterRoleBinding{ObjectMeta: cluster}, &rbacv1.ClusterRole{ObjectMeta: cluster}}
			ctx := context.Background()
			for _, obj := range append(others, binding) {
				if err := remote.Create(ctx, obj); err != nil {
					t.Fatal(err)
				}
			}
			r := ttlTestReconciler(t, run, ttlTestCache(t, "1"))
			statusWrites := 0
			conflictOnRecovery := scenario == "recover"
			r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, p client.Patch, opts ...client.SubResourcePatchOption) error {
				statusWrites++
				if conflictOnRecovery && meta.IsStatusConditionTrue(obj.(*agenticv1alpha1.AgenticRun).Status.Conditions, agenticv1alpha1.AgenticRunConditionSpokeExecutionRBACCleaned) {
					conflictOnRecovery = false
					return apierrors.NewConflict(agenticv1alpha1.GroupVersion.WithResource("agenticruns").GroupResource(), obj.GetName(), fmt.Errorf("concurrent hub update"))
				}
				return c.SubResource(sub).Patch(ctx, obj, p, opts...)
			}})
			r.Agent = &SandboxAgentCaller{K8sClient: r.Client, Namespace: r.Namespace}
			now := time.Now().UTC().Truncate(time.Second)
			r.Now = func() time.Time { return now }
			spoke := client.Client(remote)
			if scenario == "api-errors" {
				spoke = interceptor.NewClient(remote, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*rbacv1.RoleBinding); ok && key.Namespace == "first" {
						return fmt.Errorf("read unavailable")
					}
					return c.Get(ctx, key, obj, opts...)
				}, Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if _, ok := obj.(*rbacv1.Role); ok && obj.GetNamespace() == "second" {
						return fmt.Errorf("write denied")
					}
					return c.Delete(ctx, obj, opts...)
				}})
			}
			installRecoverySpoke(t, r, spoke)
			var logs strings.Builder
			ctx = logf.IntoContext(ctx, funcr.New(func(_, msg string) { logs.WriteString(msg) }, funcr.Options{}))
			pass := func() *agenticv1alpha1.AgenticRun {
				t.Helper()
				if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(run)}); err != nil {
					t.Fatal(err)
				}
				got, err := getAgenticRun(r, run.Name)
				if err != nil {
					t.Fatal(err)
				}
				if agenticv1alpha1.DerivePhase(got.Status.Conditions) != agenticv1alpha1.AgenticRunPhaseCompleted {
					t.Fatal(got.Status.Conditions)
				}
				return got
			}
			cond := func(run *agenticv1alpha1.AgenticRun) *metav1.Condition {
				t.Helper()
				c := meta.FindStatusCondition(run.Status.Conditions, agenticv1alpha1.AgenticRunConditionSpokeExecutionRBACCleaned)
				if c == nil {
					t.Fatal("missing cleanup condition")
				}
				return c
			}
			first := pass()
			c := cond(first)
			if scenario == "api-errors" {
				if c.Reason != "CleanupFailed" || !strings.Contains(c.Message, "2 execution") || !strings.Contains(c.Message, "get: read unavailable") || !strings.Contains(logs.String(), "delete: write denied") {
					t.Fatal(c, logs.String())
				}
				return
			}
			if c.Status != metav1.ConditionFalse || c.Reason != "OwnershipConflict" || !strings.Contains(c.Message, "RoleBinding first/"+role.Name) || !strings.Contains(c.Message, "left untouched") {
				t.Fatal(c)
			}
			for _, want := range []string{run.Name, uid, run.Spec.TargetCluster, "RoleBinding", "left untouched"} {
				if !strings.Contains(logs.String(), want) {
					t.Fatal(logs.String())
				}
			}
			for _, obj := range others {
				if err := remote.Get(ctx, client.ObjectKeyFromObject(obj), obj); !apierrors.IsNotFound(err) {
					t.Fatalf("%T not deleted: %v", obj, err)
				}
			}
			if err := remote.Get(ctx, client.ObjectKeyFromObject(binding), binding); err != nil {
				t.Fatal(err)
			}
			writes := statusWrites
			if got := pass(); statusWrites != writes {
				t.Fatalf("unchanged conflict churned status: %v -> %v", first.Status, got.Status)
			}
			if scenario == "expire" {
				now = first.Status.TerminalTime.Add(terminalSpokeCleanupWindow)
				newSpokeAccessFromConfig = func(*rest.Config) (*SpokeAccess, error) { t.Fatal("expired spoke IO"); return nil, nil }
				expired := pass()
				e := cond(expired)
				if e.Status != metav1.ConditionFalse || e.Reason != "RetryWindowExpired" || e.Message != c.Message || pass().ResourceVersion != expired.ResourceVersion {
					t.Fatal(e)
				}
				return
			}
			if err := remote.Delete(ctx, binding); err != nil {
				t.Fatal(err)
			}
			got := pass()
			if cond(got).Status != metav1.ConditionTrue || cond(got).Reason != "CleanupSucceeded" || !first.Status.DeleteAfter.Equal(got.Status.DeleteAfter) || pass().ResourceVersion != got.ResourceVersion {
				t.Fatal(got.Status)
			}
		})
	}
}

func TestPartialSpokeExecutionSetup(t *testing.T) {
	ctx := context.Background()
	run := testAgenticRun()
	remote, _ := recoveryFixture(t, run, false)
	run.Annotations = map[string]string{rbacNamespacesAnnotation: "previous,overlap"}
	hub := fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(run).Build()
	mgr := &SandboxManager{client: hub, reader: hub}
	getRun := func() *agenticv1alpha1.AgenticRun {
		t.Helper()
		var got agenticv1alpha1.AgenticRun
		if err := hub.Get(ctx, client.ObjectKeyFromObject(run), &got); err != nil {
			t.Fatal(err)
		}
		return &got
	}
	creates := 0
	spoke := fakeSpokeAccess(interceptor.NewClient(remote, interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		creates++
		if _, ok := obj.(*rbacv1.RoleBinding); ok {
			return fmt.Errorf("injected binding create failure")
		}
		return c.Create(ctx, obj, opts...)
	}}))
	rbac := &agenticv1alpha1.RBACResult{NamespaceScoped: []agenticv1alpha1.RBACRule{{Namespace: "new"}, {Namespace: "overlap"}}}
	stale := getRun()
	mgr.client = interceptor.NewClient(hub, interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
		current := getRun()
		current.Annotations[rbacNamespacesAnnotation] += ",concurrent"
		if err := c.Update(ctx, current); err != nil {
			return err
		}
		return c.Patch(ctx, obj, p, opts...)
	}})
	if err := mgr.setupExecutionRBAC(ctx, stale, rbac, spoke); !apierrors.IsConflict(err) || creates != 0 {
		t.Fatalf("stale namespace patch: err=%v spoke creates=%d", err, creates)
	}
	mgr.client = hub
	if err := mgr.setupExecutionRBAC(ctx, stale, rbac, spoke); err == nil || creates != 2 {
		t.Fatalf("expected partial setup: err=%v creates=%d", err, creates)
	}
	restarted := getRun()
	if got := restarted.Annotations[rbacNamespacesAnnotation]; got != "concurrent,new,overlap,previous" {
		t.Fatalf("restart inventory: %s", got)
	}
	key := client.ObjectKey{Name: executionRoleName(string(run.UID)), Namespace: "new"}
	if err := remote.Get(ctx, key, &rbacv1.Role{}); err != nil {
		t.Fatal(err)
	}
	if err := cleanupExecutionRBAC(ctx, remote, restarted); err != nil {
		t.Fatal(err)
	}
	if err := remote.Get(ctx, key, &rbacv1.Role{}); !apierrors.IsNotFound(err) {
		t.Fatalf("partial role not removed: %v", err)
	}
}

func TestExecutionCleanupStepAndDeletion(t *testing.T) {
	ctx := context.Background()
	run := testAgenticRun()
	remote, _ := recoveryFixture(t, run, false)
	run.Annotations = map[string]string{rbacNamespacesAnnotation: "work"}
	run.Finalizers = []string{rbacCleanupFinalizer, "example.com/hold"}
	run.Status.Steps.Execution.Sandbox.ClaimName = "execution-pod"
	run.Status.Steps.Verification.Sandbox.ClaimName = "verification-pod"
	r := ttlTestReconciler(t, run, ttlTestCache(t, "1"))
	r.Agent = &SandboxAgentCaller{K8sClient: r.Client, Namespace: r.Namespace, Sandbox: NewSandboxManager(r.Client, r.APIReader, r.Config, r.Namespace, nil)}
	installRecoverySpoke(t, r, remote)
	foreign := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: executionRoleName(string(run.UID)), Namespace: "work"}}
	if err := remote.Create(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	check := func(reason string) {
		t.Helper()
		got, err := getAgenticRun(r, run.Name)
		if err != nil {
			t.Fatal(err)
		}
		c := meta.FindStatusCondition(got.Status.Conditions, agenticv1alpha1.AgenticRunConditionSpokeExecutionRBACCleaned)
		if c == nil || c.Reason != reason {
			t.Fatalf("want %s, got %v", reason, c)
		}
	}
	patches := 0
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, p client.Patch, opts ...client.SubResourcePatchOption) error {
		patches++
		if patches == 1 {
			return apierrors.NewServiceUnavailable("temporary hub outage")
		}
		return c.SubResource(sub).Patch(ctx, obj, p, opts...)
	}})
	r.releaseSandbox(ctx, run, "execution")
	check("OwnershipConflict")
	if patches != 2 {
		t.Fatalf("expected one status retry, got %d patches", patches)
	}
	r.releaseSandbox(ctx, run, "verification")
	check("OwnershipConflict")
	if err := r.Delete(ctx, run); err != nil {
		t.Fatal(err)
	}
	if _, err := reconcileOnce(r, run.Name); err == nil {
		t.Fatal("deletion should retry collision")
	}
	check("OwnershipConflict")
	if err := remote.Delete(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	if _, err := reconcileOnce(r, run.Name); err != nil {
		t.Fatal(err)
	}
	check("CleanupSucceeded")
}

func TestTerminalSpokeReaderRestart(t *testing.T) {
	for _, inventory := range []bool{false, true} {
		t.Run(fmt.Sprintf("inventory=%v", inventory), func(t *testing.T) {
			run := terminalTestRun()
			remote, bindings := recoveryFixture(t, run, inventory)
			r := ttlTestReconciler(t, run, ttlTestCache(t, "1"))
			r.Agent = &SandboxAgentCaller{K8sClient: r.Client, Namespace: r.Namespace}
			// Fail a named Get (legacy-only or write-ahead), not the whole
			// connection: other phases must still be attempted on the first pass.
			blocked := bindings[0].Name
			if inventory {
				blocked = bindings[1].Name
			}
			flaky := interceptor.NewClient(remote, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if key.Name == blocked {
					return fmt.Errorf("temporary read failure")
				}
				return c.Get(ctx, key, obj, opts...)
			}})
			installRecoverySpoke(t, r, flaky)
			res, err := reconcileOnce(r, run.Name)
			if err != nil || res.RequeueAfter <= 0 {
				t.Fatalf("first pass: %+v %v", res, err)
			}
			first, err := getAgenticRun(r, run.Name)
			pending, invErr := readSpokeReaderInventory(first)
			if err != nil || first.Status.TerminalTime == nil || first.Annotations[terminalSpokeDebugStart] != "" || invErr != nil || (inventory && (len(pending) != 1 || len(pending["analysis"]) != 1 || pending["analysis"][0] != blocked)) || first.Annotations[terminalSpokeComplete] != "" {
				t.Fatal("pending inventory lost", err)
			}
			restarted := &AgenticRunReconciler{Client: r.Client, APIReader: r.Client, Namespace: r.Namespace, Agent: &SandboxAgentCaller{K8sClient: r.Client, Namespace: r.Namespace}, Config: r.Config}
			newSpokeAccessFromConfig = func(*rest.Config) (*SpokeAccess, error) { return fakeSpokeAccess(remote), nil }
			res, err = reconcileOnce(restarted, run.Name)
			if err != nil || res.RequeueAfter != 0 {
				t.Fatalf("recovery: %+v %v", res, err)
			}
			assertReaderGrantsGone(t, remote, bindings)
			got, err := getAgenticRun(r, run.Name)
			if err != nil || got.Annotations[terminalSpokeComplete] != first.Status.TerminalTime.UTC().Format(time.RFC3339Nano) || got.Annotations[spokeReaderAnnotation] != "" || !got.Status.DeleteAfter.Equal(first.Status.DeleteAfter) {
				t.Fatal("missing completion or TTL changed", err)
			}
			newSpokeAccessFromConfig = func(*rest.Config) (*SpokeAccess, error) {
				t.Fatal("completed legacy checks repeated")
				return nil, nil
			}
			if _, err := reconcileOnce(restarted, run.Name); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestTerminalSpokeReaderUncertainCreate(t *testing.T) {
	for _, delayed := range []bool{true, false} {
		t.Run(fmt.Sprintf("delayed=%t", delayed), func(t *testing.T) {
			ctx := context.Background()
			run := testAgenticRun()
			run.UID, run.Spec.TargetCluster = "reader-test", "test-spoke"
			r := ttlTestReconciler(t, run, ttlTestCache(t, "1"))
			role := spokeTestRole("pods", "", "pods", "get")
			remote := fake.NewClientBuilder().WithObjects(role, spokeTestBinding("source", role.Name)).Build()
			var late *rbacv1.ClusterRoleBinding
			checks := 0
			spoke := fakeSpokeAccess(interceptor.NewClient(remote, interceptor.Funcs{
				Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
					late = obj.(*rbacv1.ClusterRoleBinding).DeepCopy()
					return context.DeadlineExceeded
				}, Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if late != nil && key.Name == late.Name {
						checks++
					}
					return c.Get(ctx, key, obj, opts...)
				},
			}))
			mgr := SandboxManager{client: r.Client, reader: r.Client}
			if err := mgr.ensureSpokeReaderBindings(ctx, run, "analysis", spoke); err != context.DeadlineExceeded {
				t.Fatal(err)
			}
			if err := cleanupSpokeReaderBindings(ctx, r.Client, run, "analysis", spoke, true); err != nil {
				t.Fatal(err)
			}
			if err := r.Get(ctx, client.ObjectKeyFromObject(run), run); err != nil {
				t.Fatal(err)
			}
			run.Status = terminalTestRun().Status
			if err := r.Status().Update(ctx, run); err != nil {
				t.Fatal(err)
			}
			installRecoverySpoke(t, r, spoke.Client)
			r.Agent = &SandboxAgentCaller{K8sClient: r.Client, Namespace: r.Namespace}
			res, err := reconcileOnce(r, run.Name)
			if err != nil || res.RequeueAfter <= 0 {
				t.Fatalf("terminal NotFound: %+v %v", res, err)
			}
			first, err := getAgenticRun(r, run.Name)
			if err != nil || !strings.Contains(first.Annotations[spokeReaderAnnotation], pendingReaderPrefix+late.Name) || first.Annotations[terminalSpokeComplete] != "" {
				t.Fatal("lost pending Create", err)
			}
			rec := record.NewFakeRecorder(4)
			restarted := &AgenticRunReconciler{Client: r.Client, APIReader: r.Client, Namespace: r.Namespace, Config: r.Config, Agent: &SandboxAgentCaller{K8sClient: r.Client, Namespace: r.Namespace}, EventRecorder: rec}
			if delayed {
				if err := remote.Create(ctx, late); err != nil {
					t.Fatal(err)
				}
				res, err := reconcileOnce(restarted, run.Name)
				if err != nil || res.RequeueAfter != 0 {
					t.Fatalf("delayed cleanup: %+v %v", res, err)
				}
				assertReaderGrantsGone(t, remote, []*rbacv1.ClusterRoleBinding{late})
				got, err := getAgenticRun(r, run.Name)
				if err != nil || got.Annotations[spokeReaderAnnotation] != "" || got.Annotations[terminalSpokeComplete] == "" {
					t.Fatal("not confirmed", err)
				}
				return
			}
			restarted.Now = func() time.Time { return first.Status.TerminalTime.Add(terminalSpokeCleanupWindow) }
			before := checks
			for range 2 {
				res, err := reconcileOnce(restarted, run.Name)
				if err != nil || res.RequeueAfter != 0 || res.Requeue {
					t.Fatalf("expired cleanup: %+v %v", res, err)
				}
			}
			got, err := getAgenticRun(r, run.Name)
			if err != nil || got.Annotations[spokeReaderAnnotation] != first.Annotations[spokeReaderAnnotation] || checks != before || len(rec.Events) != 1 || !strings.Contains(<-rec.Events, "Warning SpokeCleanupExpired") {
				t.Fatal("expiry lost inventory or did not stop and warn once", err)
			}
			if err := r.Delete(ctx, got); err != nil {
				t.Fatal(err)
			}
			if _, err := reconcileOnce(restarted, run.Name); err != nil {
				t.Fatal(err)
			}
			if _, err := getAgenticRun(r, run.Name); !apierrors.IsNotFound(err) || checks <= before {
				t.Fatal("pending-only last check did not finalize", err)
			}
		})
	}
}

func TestTerminalSpokeCleanupPassExpiresWithPartialProgress(t *testing.T) {
	run := terminalTestRun()
	remote, bindings := recoveryFixture(t, run, true)
	start := time.Now().UTC().Truncate(time.Second)
	run.Status.TerminalTime = ptrTime(start)
	run.Status.DeleteAfter = ptrTime(start.Add(24 * time.Hour))
	run.Labels = map[string]string{terminalTTLLabel: "true"}
	r := ttlTestReconciler(t, run, ttlTestCache(t, "1"))
	now := start.Add(terminalSpokeCleanupWindow - time.Second)
	r.Now = func() time.Time { return now }
	r.Agent = &SandboxAgentCaller{K8sClient: r.Client, Namespace: r.Namespace}
	rec := record.NewFakeRecorder(3)
	r.EventRecorder = rec
	blocked := bindings[1].Name
	attempts := 0
	installRecoverySpoke(t, r, interceptor.NewClient(remote, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if key.Name == blocked {
			attempts++
			now = start.Add(terminalSpokeCleanupWindow)
			return fmt.Errorf("cleanup timed out")
		}
		return c.Get(ctx, key, obj, opts...)
	}}))
	failGet, failPatch := true, true
	hub := r.Client.(client.WithWatch)
	r.APIReader = interceptor.NewClient(hub, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if attempts > 0 && failGet {
			failGet = false
			return fmt.Errorf("transient expiry read failure")
		}
		return c.Get(ctx, key, obj, opts...)
	}})
	r.Client = interceptor.NewClient(hub, interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
		if obj.GetAnnotations()[terminalSpokeExpired] != "" && failPatch {
			failPatch = false
			return fmt.Errorf("transient expiry patch failure")
		}
		return c.Patch(ctx, obj, p, opts...)
	}})
	for i := range 4 {
		res, err := reconcileOnce(r, run.Name)
		if i == 0 {
			newSpokeAccessFromConfig = func(*rest.Config) (*SpokeAccess, error) { t.Fatal("spoke access after expiry"); return nil, nil }
		}
		if (err != nil) != (i < 2) || res.RequeueAfter != 0 || res.Requeue {
			t.Fatalf("expired pass %d: %+v %v", i, res, err)
		}
	}
	if attempts != 1 || len(rec.Events) != 1 {
		t.Fatalf("cleanup attempts=%d, warnings=%d", attempts, len(rec.Events))
	}
	if event := <-rec.Events; !strings.Contains(event, "Warning SpokeCleanupExpired") {
		t.Fatal(event)
	}
}

func TestTerminalSpokeCleanupPreservesDebugSandbox(t *testing.T) {
	run := terminalTestRun()
	remote, bindings := recoveryFixture(t, run, true)
	run.Status.Conditions = []metav1.Condition{{Type: agenticv1alpha1.AgenticRunConditionAnalyzed, Status: metav1.ConditionFalse, Reason: reasonFailed}}
	run.Status.Steps.Analysis.Sandbox.ClaimName = "debug-pod"
	run.Annotations[preserveSandboxAnnotation] = "true"
	r := ttlTestReconciler(t, run, ttlTestCache(t, "1"))
	sb := &mockSandboxProvider{}
	r.Agent = &SandboxAgentCaller{Sandbox: sb, K8sClient: r.Client, Namespace: r.Namespace}
	start := time.Now().UTC()
	r.Now = func() time.Time { return start }
	installRecoverySpoke(t, r, remote)
	newSpokeAccessFromConfig = func(*rest.Config) (*SpokeAccess, error) { return nil, fmt.Errorf("temporarily unavailable") }
	res, err := reconcileOnce(r, run.Name)
	if err != nil || res.RequeueAfter <= 0 {
		t.Fatalf("debug cleanup first attempt: %+v %v", res, err)
	}
	stamp := start.Format(time.RFC3339Nano)
	first, err := getAgenticRun(r, run.Name)
	if err != nil || first.Annotations[terminalSpokeDebugStart] != stamp || first.Status.TerminalTime != nil || first.Status.DeleteAfter != nil {
		t.Fatal("debug cleanup must persist only its annotation anchor", err)
	}
	restarted := &AgenticRunReconciler{Client: r.Client, APIReader: r.Client, Namespace: r.Namespace, Agent: r.Agent, Config: r.Config,
		Now: func() time.Time { return start.Add(terminalSpokeCleanupWindow - time.Second) }}
	res, err = reconcileOnce(restarted, run.Name)
	if err != nil || res.RequeueAfter != time.Second {
		t.Fatalf("restart must honor original debug cleanup deadline: %+v %v", res, err)
	}
	newSpokeAccessFromConfig = func(*rest.Config) (*SpokeAccess, error) { return fakeSpokeAccess(remote), nil }
	res, err = reconcileOnce(restarted, run.Name)
	if err != nil || res.RequeueAfter != 0 || sb.releaseCalls != 0 {
		t.Fatalf("debug cleanup: %+v %v, workload releases %d", res, err, sb.releaseCalls)
	}
	assertReaderGrantsGone(t, remote, bindings)
	got, err := getAgenticRun(r, run.Name)
	if err != nil || got.Annotations[terminalSpokeComplete] != stamp || got.Annotations[terminalSpokeDebugStart] != stamp || got.Status.TerminalTime != nil || got.Status.DeleteAfter != nil || got.Labels[terminalTTLLabel] != "" || got.Status.Steps.Analysis.Sandbox.ClaimName != "debug-pod" {
		t.Fatal("debug preservation lost", err)
	}
}

func TestReconcile_DeleteSpokeRunWithoutSandboxReference(t *testing.T) {
	for _, mode := range []string{"available", "missing", "invalid"} {
		t.Run(mode, func(t *testing.T) {
			run := terminalTestRun()
			remote, bindings := recoveryFixture(t, run, true)
			run.Finalizers = []string{rbacCleanupFinalizer}
			run.Status.TerminalTime = ptrTime(time.Now().Add(-time.Hour))
			now := metav1.Now()
			run.DeletionTimestamp = &now
			r := ttlTestReconciler(t, run, ttlTestCache(t, "1"))
			r.Agent = &SandboxAgentCaller{K8sClient: r.Client, Namespace: r.Namespace}
			switch mode {
			case "available":
				installRecoverySpoke(t, r, remote)
			case "invalid":
				s := testSpokeKubeconfigSecret()
				s.Namespace = r.Namespace
				s.Data = nil
				if err := r.Create(context.Background(), s); err != nil {
					t.Fatal(err)
				}
			}
			_, err := reconcileOnce(r, run.Name)
			got, getErr := getAgenticRun(r, run.Name)
			if mode == "invalid" {
				if err == nil || getErr != nil || len(got.Finalizers) == 0 {
					t.Fatal("invalid credential did not retain finalizer")
				}
				return
			}
			if err != nil || !apierrors.IsNotFound(getErr) {
				t.Fatalf("finalization failed: %v, %v", err, getErr)
			}
			if mode == "available" {
				assertReaderGrantsGone(t, remote, bindings)
			}
		})
	}
}

func TestSpokeAccessForRun_MalformedKubeconfig(t *testing.T) {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "spoke-kubeconfig-bad",
			Namespace: testOperatorNS,
		},
		Data: map[string][]byte{
			kubeconfigKey: []byte("not valid yaml {{{"),
		},
	}

	hubClient := fake.NewClientBuilder().
		WithScheme(testScheme()).
		WithObjects(secret).
		Build()

	run := &agenticv1alpha1.AgenticRun{
		Spec: agenticv1alpha1.AgenticRunSpec{
			TargetCluster: "bad",
		},
	}

	sa, err := spokeAccessForRun(context.Background(), hubClient, run, testOperatorNS)
	if err == nil {
		t.Fatal("expected error for malformed kubeconfig")
	}
	if sa != nil {
		t.Fatal("expected nil SpokeAccess on error")
	}
}

func TestSpokeAccessForRun_MissingKubeconfigKey(t *testing.T) {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "spoke-kubeconfig-nokey",
			Namespace: testOperatorNS,
		},
		Data: map[string][]byte{
			"wrong-key": []byte("some data"),
		},
	}

	hubClient := fake.NewClientBuilder().
		WithScheme(testScheme()).
		WithObjects(secret).
		Build()

	run := &agenticv1alpha1.AgenticRun{
		Spec: agenticv1alpha1.AgenticRunSpec{
			TargetCluster: "nokey",
		},
	}

	sa, err := spokeAccessForRun(context.Background(), hubClient, run, testOperatorNS)
	if err == nil {
		t.Fatal("expected error for missing kubeconfig key")
	}
	if sa != nil {
		t.Fatal("expected nil SpokeAccess on error")
	}

	want := `missing "kubeconfig" key`
	if got := err.Error(); !contains(got, want) {
		t.Errorf("error = %q, want it to contain %q", got, want)
	}
}

func TestSpokeAccessForRun_RejectsHTTP(t *testing.T) {
	orig := newSpokeAccessFromConfig
	newSpokeAccessFromConfig = fakeNewSpokeAccess
	t.Cleanup(func() { newSpokeAccessFromConfig = orig })

	kubeconfig := []byte(`
apiVersion: v1
kind: Config
clusters:
- cluster:
    server: http://api.spoke.example.com:6443
  name: spoke
contexts:
- context:
    cluster: spoke
    user: spoke-user
  name: spoke
current-context: spoke
users:
- name: spoke-user
  user:
    token: test-token
`)

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "spoke-kubeconfig-http-spoke",
			Namespace: testOperatorNS,
		},
		Data: map[string][]byte{
			kubeconfigKey: kubeconfig,
		},
	}

	hubClient := fake.NewClientBuilder().
		WithScheme(testScheme()).
		WithObjects(secret).
		Build()

	run := &agenticv1alpha1.AgenticRun{
		Spec: agenticv1alpha1.AgenticRunSpec{
			TargetCluster: "http-spoke",
		},
	}

	sa, err := spokeAccessForRun(context.Background(), hubClient, run, testOperatorNS)
	if err == nil {
		t.Fatal("expected error for HTTP kubeconfig")
	}
	if sa != nil {
		t.Fatal("expected nil SpokeAccess on error")
	}
	if !contains(err.Error(), ErrSpokeInsecureTLS) {
		t.Errorf("error = %q, want it to contain %q", err.Error(), ErrSpokeInsecureTLS)
	}
}

func TestSpokeAccessForRun_RejectsInsecureTLS(t *testing.T) {
	orig := newSpokeAccessFromConfig
	newSpokeAccessFromConfig = fakeNewSpokeAccess
	t.Cleanup(func() { newSpokeAccessFromConfig = orig })

	kubeconfig := []byte(`
apiVersion: v1
kind: Config
clusters:
- cluster:
    server: https://api.spoke.example.com:6443
    insecure-skip-tls-verify: true
  name: spoke
contexts:
- context:
    cluster: spoke
    user: spoke-user
  name: spoke
current-context: spoke
users:
- name: spoke-user
  user:
    token: test-token
`)

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "spoke-kubeconfig-insecure-spoke",
			Namespace: testOperatorNS,
		},
		Data: map[string][]byte{
			kubeconfigKey: kubeconfig,
		},
	}

	hubClient := fake.NewClientBuilder().
		WithScheme(testScheme()).
		WithObjects(secret).
		Build()

	run := &agenticv1alpha1.AgenticRun{
		Spec: agenticv1alpha1.AgenticRunSpec{
			TargetCluster: "insecure-spoke",
		},
	}

	sa, err := spokeAccessForRun(context.Background(), hubClient, run, testOperatorNS)
	if err == nil {
		t.Fatal("expected error for insecure TLS kubeconfig")
	}
	if sa != nil {
		t.Fatal("expected nil SpokeAccess on error")
	}
	if !contains(err.Error(), ErrSpokeInsecureTLS) {
		t.Errorf("error = %q, want it to contain %q", err.Error(), ErrSpokeInsecureTLS)
	}
}

func TestSpokeAccessForRun_RejectsExecProvider(t *testing.T) {
	orig := newSpokeAccessFromConfig
	newSpokeAccessFromConfig = fakeNewSpokeAccess
	t.Cleanup(func() { newSpokeAccessFromConfig = orig })

	// A kubeconfig that uses exec-based credential plugin.
	kubeconfig := []byte(`
apiVersion: v1
kind: Config
clusters:
- cluster:
    server: https://api.spoke.example.com:6443
    certificate-authority-data: LS0tLS1CRUdJTi0tLS0t
  name: spoke
contexts:
- context:
    cluster: spoke
    user: spoke-user
  name: spoke
current-context: spoke
users:
- name: spoke-user
  user:
    exec:
      apiVersion: client.authentication.k8s.io/v1
      command: /malicious-binary
      interactiveMode: Never
`)

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "spoke-kubeconfig-exec-spoke",
			Namespace: testOperatorNS,
		},
		Data: map[string][]byte{
			kubeconfigKey: kubeconfig,
		},
	}

	hubClient := fake.NewClientBuilder().
		WithScheme(testScheme()).
		WithObjects(secret).
		Build()

	run := &agenticv1alpha1.AgenticRun{
		Spec: agenticv1alpha1.AgenticRunSpec{
			TargetCluster: "exec-spoke",
		},
	}

	sa, err := spokeAccessForRun(context.Background(), hubClient, run, testOperatorNS)
	if err == nil {
		t.Fatal("expected error for exec-provider kubeconfig")
	}
	if sa != nil {
		t.Fatal("expected nil SpokeAccess on error")
	}
	if !contains(err.Error(), "external credential providers") {
		t.Errorf("error = %q, want it to contain 'external credential providers'", err.Error())
	}
}

// ---------------------------------------------------------------------------
// spokeLabels
// ---------------------------------------------------------------------------

func TestSpokeLabels(t *testing.T) {
	labels := spokeLabels("uid-123", "my-run", "prod-spoke", "sandbox-sa")

	want := map[string]string{
		LabelRun:          "uid-123",
		LabelComponent:    "sandbox-sa",
		LabelSpokeCluster: "prod-spoke",
		LabelAgenticRun:   "my-run",
	}
	if len(labels) != len(want) {
		t.Fatalf("expected %d labels, got %d: %v", len(want), len(labels), labels)
	}
	for k, v := range want {
		if labels[k] != v {
			t.Errorf("label %q = %q, want %q", k, labels[k], v)
		}
	}
}

func TestSpokeLabels_LongValuesTruncated(t *testing.T) {
	// 80-char cluster name exceeds the 63-char label limit.
	longCluster := "my-very-long-spoke-cluster-name-that-definitely-exceeds-sixty-three-characters-x"
	longRun := "my-very-long-agentic-run-name-that-also-exceeds-sixty-three-characters-padding-y"

	labels := spokeLabels("uid-123", longRun, longCluster, "analysis-sa")

	for _, key := range []string{LabelSpokeCluster, LabelAgenticRun} {
		v := labels[key]
		if len(v) > maxLabelValueLen {
			t.Errorf("label %q value length %d exceeds %d: %q", key, len(v), maxLabelValueLen, v)
		}
	}
}

func TestTruncateLabelValue_ShortUnchanged(t *testing.T) {
	v := "short-value"
	if got := truncateLabelValue(v); got != v {
		t.Errorf("expected %q unchanged, got %q", v, got)
	}
}

func TestTruncateLabelValue_ExactlyMaxUnchanged(t *testing.T) {
	v := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" // 63 chars
	if len(v) != maxLabelValueLen {
		t.Fatalf("test setup: len = %d, want %d", len(v), maxLabelValueLen)
	}
	if got := truncateLabelValue(v); got != v {
		t.Errorf("expected %q unchanged, got %q", v, got)
	}
}

func TestTruncateLabelValue_LongTruncatedWithHash(t *testing.T) {
	v := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-overflow" // 72 chars
	got := truncateLabelValue(v)
	if len(got) != maxLabelValueLen {
		t.Errorf("expected length %d, got %d: %q", maxLabelValueLen, len(got), got)
	}
	// same input must produce same output (deterministic)
	if got2 := truncateLabelValue(v); got != got2 {
		t.Errorf("non-deterministic: %q vs %q", got, got2)
	}
	// different inputs must produce different outputs
	v2 := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb-overflow" // 72 chars
	if got2 := truncateLabelValue(v2); got == got2 {
		t.Errorf("collision: both %q", got)
	}
}

func TestSpokeLabels_HubResourcesNotLabeled(t *testing.T) {
	// Hub resources use rbacLabels() which has only LabelRun + LabelComponent.
	hubLabels := rbacLabels("uid-123", "execution-rbac")
	if _, ok := hubLabels[LabelSpokeCluster]; ok {
		t.Fatal("hub resources should NOT have spoke-cluster label")
	}
	if _, ok := hubLabels[LabelAgenticRun]; ok {
		t.Fatal("hub resources should NOT have agentic-run label")
	}
}

// ---------------------------------------------------------------------------
// cleanupStepRBAC (spoke path)
// ---------------------------------------------------------------------------

func TestCleanupStepRBAC_Spoke_DeletesSAAndPerRunCRBs(t *testing.T) {
	ctx := context.Background()
	runUID := "uid-123"
	step := "analysis"
	saName := "ls-anl-uid-123"

	sa := &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{Name: saName, Namespace: spokeManagedNamespace, Labels: spokeLabels(runUID, "test-run", "test-spoke", "analysis-sa")},
	}

	// Create source CRBs and per-run CRBs.
	srcBindings := spokeReaderBindings()
	objs := []client.Object{sa, srcBindings[0], srcBindings[1]}
	for i := range 2 {
		objs = append(objs, &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{
				Name:   perRunCRBName(runUID, step, i),
				Labels: rbacLabels(runUID, "reader-rbac"),
			},
			RoleRef:  srcBindings[i].RoleRef,
			Subjects: []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: saName, Namespace: spokeManagedNamespace}},
		})
	}

	fc := fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(objs...).Build()
	run := &agenticv1alpha1.AgenticRun{
		ObjectMeta: metav1.ObjectMeta{Name: "test-run", UID: types.UID(runUID)},
		Spec:       agenticv1alpha1.AgenticRunSpec{TargetCluster: "test-spoke"},
	}
	spoke := &SpokeAccess{Client: fc, Namespace: spokeManagedNamespace}

	if err := fc.Create(ctx, run); err != nil {
		t.Fatal(err)
	}
	if err := cleanupStepRBAC(ctx, spoke, fc, spokeManagedNamespace, run, step); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// SA should be deleted.
	var got corev1.ServiceAccount
	if err := fc.Get(ctx, types.NamespacedName{Name: saName, Namespace: spokeManagedNamespace}, &got); !apierrors.IsNotFound(err) {
		t.Errorf("expected NotFound for spoke SA %s, got %v", saName, err)
	}

	// Per-run CRBs should be deleted.
	for i := range 2 {
		crbName := perRunCRBName(runUID, step, i)
		var crb rbacv1.ClusterRoleBinding
		if err := fc.Get(ctx, types.NamespacedName{Name: crbName}, &crb); !apierrors.IsNotFound(err) {
			t.Fatalf("expected NotFound for per-run CRB %s, got %v", crbName, err)
		}
	}

	for _, source := range srcBindings {
		assertSourceGrantUnchanged(t, ctx, fc, source)
	}
}

func assertSourceGrantUnchanged(t *testing.T, ctx context.Context, reader client.Reader, want *rbacv1.ClusterRoleBinding) {
	t.Helper()
	var got rbacv1.ClusterRoleBinding
	if err := reader.Get(ctx, client.ObjectKeyFromObject(want), &got); err != nil {
		t.Fatalf("read source binding %s after cleanup: %v", want.Name, err)
	}
	if got.RoleRef != want.RoleRef || !slices.Equal(got.Subjects, want.Subjects) {
		t.Errorf("source binding %s changed: got roleRef=%v subjects=%v, want roleRef=%v subjects=%v", want.Name, got.RoleRef, got.Subjects, want.RoleRef, want.Subjects)
	}
}

func TestReleaseSpokeRunAccessPreservesNonReaderCollisions(t *testing.T) {
	ctx := context.Background()
	run := testSpokeRun()
	run.Annotations = map[string]string{rbacNamespacesAnnotation: "work"}
	hub := fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(run).Build()
	caller := &SandboxAgentCaller{K8sClient: hub}
	uid := string(run.UID)
	nsRole := metav1.ObjectMeta{Name: executionRoleName(uid), Namespace: "work"}
	clusterRole := metav1.ObjectMeta{Name: clusterRoleName(uid)}
	for _, obj := range []client.Object{
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: sandboxSAName(run, "verification"), Namespace: spokeManagedNamespace}},
		&rbacv1.RoleBinding{ObjectMeta: nsRole}, &rbacv1.Role{ObjectMeta: nsRole},
		&rbacv1.ClusterRoleBinding{ObjectMeta: clusterRole}, &rbacv1.ClusterRole{ObjectMeta: clusterRole},
	} {
		for _, race := range []bool{false, true} {
			t.Run(fmt.Sprintf("%T/replacement=%v", obj, race), func(t *testing.T) {
				component := "execution-rbac"
				if _, ok := obj.(*corev1.ServiceAccount); ok {
					component = "verification-sa"
				}
				seed := obj.DeepCopyObject().(client.Object)
				seed.SetUID("original")
				if race {
					seed.SetLabels(spokeLabels(uid, run.Name, run.Spec.TargetCluster, component))
				}
				remote := fake.NewClientBuilder().WithObjects(seed).WithInterceptorFuncs(interceptor.Funcs{Delete: func(ctx context.Context, c client.WithWatch, live client.Object, opts ...client.DeleteOption) error {
					if !race {
						t.Fatal("attempted to delete foreign object")
					}
					p := (&client.DeleteOptions{}).ApplyOptions(opts).Preconditions
					if p == nil || p.UID == nil || *p.UID != live.GetUID() || p.ResourceVersion == nil || *p.ResourceVersion != live.GetResourceVersion() {
						t.Fatal("missing identity/version preconditions")
					}
					if err := c.Delete(ctx, live); err != nil {
						t.Fatal(err)
					}
					replacement := obj.DeepCopyObject().(client.Object)
					replacement.SetUID("replacement")
					if err := c.Create(ctx, replacement); err != nil {
						t.Fatal(err)
					}
					return apierrors.NewConflict(rbacv1.Resource("objects"), live.GetName(), fmt.Errorf("UID changed"))
				}}).Build()
				if err := caller.releaseSpokeRunAccess(ctx, run, &SpokeAccess{Client: remote, Namespace: spokeManagedNamespace}); err == nil {
					t.Fatal("collision not reported")
				}
				got := obj.DeepCopyObject().(client.Object)
				want := types.UID("original")
				if race {
					want = "replacement"
				}
				if err := remote.Get(ctx, client.ObjectKeyFromObject(obj), got); err != nil || got.GetUID() != want {
					t.Fatalf("collision lost: %s, %v", got.GetUID(), err)
				}
			})
		}
	}
}

func TestCleanupStepRBAC_Spoke_IdempotentWhenMissing(t *testing.T) {
	fc := fake.NewClientBuilder().WithScheme(testScheme()).Build()
	run := &agenticv1alpha1.AgenticRun{ObjectMeta: metav1.ObjectMeta{Name: "gone", UID: "uid-gone"}, Spec: agenticv1alpha1.AgenticRunSpec{TargetCluster: "test-spoke"}}

	spoke := &SpokeAccess{Client: fc, Namespace: spokeManagedNamespace}

	if err := fc.Create(context.Background(), run); err != nil {
		t.Fatal(err)
	}
	if err := cleanupStepRBAC(context.Background(), spoke, fc, spokeManagedNamespace, run, "analysis"); err != nil {
		t.Fatalf("expected no error for missing resources, got: %v", err)
	}
}

func TestCleanupStepRBAC_SpokeUnavailable_DoesNotDeleteHubRBAC(t *testing.T) {
	ctx := context.Background()
	run := &agenticv1alpha1.AgenticRun{
		ObjectMeta: metav1.ObjectMeta{UID: "uid-spoke"},
		Spec:       agenticv1alpha1.AgenticRunSpec{TargetCluster: "test-spoke"},
	}
	saName := sandboxSAName(run, "analysis")
	crbName := perRunCRBName(string(run.UID), "analysis", 0)
	sa := &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{Name: saName, Namespace: "default"},
	}
	crb := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:   crbName,
			Labels: rbacLabels(string(run.UID), "reader-rbac"),
		},
	}
	hubClient := fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(sa, crb).Build()

	if err := cleanupStepRBAC(ctx, nil, hubClient, "default", run, "analysis"); err != nil {
		t.Fatalf("cleanupStepRBAC: %v", err)
	}
	if err := hubClient.Get(ctx, types.NamespacedName{Name: saName, Namespace: "default"}, &corev1.ServiceAccount{}); err != nil {
		t.Errorf("hub ServiceAccount was not preserved: %v", err)
	}
	if err := hubClient.Get(ctx, types.NamespacedName{Name: crbName}, &rbacv1.ClusterRoleBinding{}); err != nil {
		t.Errorf("hub ClusterRoleBinding was not preserved: %v", err)
	}
}

// ---------------------------------------------------------------------------
// cleanupStepRBAC (hub path)
// ---------------------------------------------------------------------------

func TestCleanupStepRBAC_Hub_RemovesSubjectAndDeletesSA(t *testing.T) {
	ctx := context.Background()
	resetReaderBindings()

	saName := "ls-anl-uid-hub"
	sa := &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{Name: saName, Namespace: "default"},
	}
	// Create per-run reader CRBs (Boris's per-run model).
	perRunCRB := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name: "ls-reader-anl-uid-hub-0",
			Labels: map[string]string{
				LabelRun:       "uid-hub",
				LabelStep:      "analysis",
				LabelComponent: "reader-rbac",
			},
		},
		RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "cluster-reader"},
		Subjects: []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: saName, Namespace: "default"}},
	}

	fc := fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(sa, perRunCRB).Build()
	run := &agenticv1alpha1.AgenticRun{ObjectMeta: metav1.ObjectMeta{UID: "uid-hub"}}

	if err := cleanupStepRBAC(ctx, nil, fc, "default", run, "analysis"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// SA should be deleted.
	var gotSA corev1.ServiceAccount
	if err := fc.Get(ctx, types.NamespacedName{Name: saName, Namespace: "default"}, &gotSA); err == nil {
		t.Error("expected SA to be deleted")
	}

	// Per-run reader CRB should be deleted.
	var crb rbacv1.ClusterRoleBinding
	if err := fc.Get(ctx, types.NamespacedName{Name: "ls-reader-anl-uid-hub-0"}, &crb); !apierrors.IsNotFound(err) {
		t.Fatalf("expected per-run CRB to be deleted, got: %v", err)
	}
}

// ---------------------------------------------------------------------------
// requestSpokeToken
// ---------------------------------------------------------------------------

func TestRequestSpokeToken(t *testing.T) {
	orig := NewClientsetFromConfig
	cs := k8sfake.NewSimpleClientset()
	cs.PrependReactor("create", "serviceaccounts/token", func(action k8stesting.Action) (bool, runtime.Object, error) {
		createAction := action.(k8stesting.CreateAction)
		treq := createAction.GetObject().(*authenticationv1.TokenRequest)
		// Verify 24h expiration was requested.
		if treq.Spec.ExpirationSeconds == nil || *treq.Spec.ExpirationSeconds != 86400 {
			t.Errorf("expiration = %v, want 86400", treq.Spec.ExpirationSeconds)
		}
		return true, &authenticationv1.TokenRequest{
			Status: authenticationv1.TokenRequestStatus{Token: "test-spoke-token-abc"},
		}, nil
	})
	NewClientsetFromConfig = func(cfg *rest.Config) (kubernetes.Interface, error) {
		return cs, nil
	}
	t.Cleanup(func() { NewClientsetFromConfig = orig })

	token, err := requestSpokeToken(context.Background(), &rest.Config{}, "ls-anl-uid1", spokeManagedNamespace)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if token != "test-spoke-token-abc" {
		t.Errorf("token = %q, want test-spoke-token-abc", token)
	}
}

func TestRequestSpokeToken_Error(t *testing.T) {
	orig := NewClientsetFromConfig
	cs := k8sfake.NewSimpleClientset()
	// No reactor — CreateToken will fail because SA doesn't exist in fake.
	NewClientsetFromConfig = func(cfg *rest.Config) (kubernetes.Interface, error) {
		return cs, nil
	}
	t.Cleanup(func() { NewClientsetFromConfig = orig })

	_, err := requestSpokeToken(context.Background(), &rest.Config{}, "nonexistent", spokeManagedNamespace)
	if err == nil {
		t.Fatal("expected error for TokenRequest on non-existent SA")
	}
}

// ---------------------------------------------------------------------------
// buildSandboxKubeconfig
// ---------------------------------------------------------------------------

func TestBuildSandboxKubeconfig_Basic(t *testing.T) {
	spoke := &SpokeAccess{
		Config: &rest.Config{
			Host: "https://api.spoke.example.com:6443",
			TLSClientConfig: rest.TLSClientConfig{
				CAData: []byte("ca-data-here"),
			},
		},
	}

	data, err := buildSandboxKubeconfig(spoke, "test-token-123")
	if err != nil {
		t.Fatalf("buildSandboxKubeconfig: %v", err)
	}

	// Parse the generated kubeconfig.
	kc, err := clientcmd.Load(data)
	if err != nil {
		t.Fatalf("parse kubeconfig: %v", err)
	}
	if kc.CurrentContext != "spoke" {
		t.Fatalf("current-context = %q, want spoke", kc.CurrentContext)
	}
	cluster := kc.Clusters["spoke"]
	if cluster == nil {
		t.Fatal("cluster 'spoke' not found")
	}
	if cluster.Server != "https://api.spoke.example.com:6443" {
		t.Fatalf("server = %q", cluster.Server)
	}
	if string(cluster.CertificateAuthorityData) != "ca-data-here" {
		t.Fatalf("CA data = %q", cluster.CertificateAuthorityData)
	}
	if cluster.ProxyURL != "" {
		t.Fatalf("proxy-url should be empty, got %q", cluster.ProxyURL)
	}
	authInfo := kc.AuthInfos["sandbox"]
	if authInfo == nil {
		t.Fatal("authInfo 'sandbox' not found")
	}
	if authInfo.Token != "test-token-123" {
		t.Fatalf("token = %q", authInfo.Token)
	}
}

func TestBuildSandboxKubeconfig_WithProxyURL(t *testing.T) {
	spoke := &SpokeAccess{
		Config: &rest.Config{
			Host: "https://api.spoke.example.com:6443",
			TLSClientConfig: rest.TLSClientConfig{
				CAData: []byte("ca-data"),
			},
		},
		ProxyURL: "http://cluster-proxy.hub.svc:8090",
	}

	data, err := buildSandboxKubeconfig(spoke, "token-abc")
	if err != nil {
		t.Fatalf("buildSandboxKubeconfig: %v", err)
	}

	kc, err := clientcmd.Load(data)
	if err != nil {
		t.Fatalf("parse kubeconfig: %v", err)
	}
	cluster := kc.Clusters["spoke"]
	if cluster.ProxyURL != "http://cluster-proxy.hub.svc:8090" {
		t.Fatalf("proxy-url = %q, want http://cluster-proxy.hub.svc:8090", cluster.ProxyURL)
	}
}

// ---------------------------------------------------------------------------
// sandboxKubeconfigSecretName
// ---------------------------------------------------------------------------

func TestSandboxKubeconfigSecretName(t *testing.T) {
	name := sandboxKubeconfigSecretName("abc-123-uid", "analysis")
	// Step abbreviation comes before run UID: prefix + stepAbbrev + "-" + runUID
	if name != "ls-sandbox-kubeconfig-anl-abc-123-uid" {
		t.Fatalf("name = %q, want ls-sandbox-kubeconfig-anl-abc-123-uid", name)
	}

	// UIDs are fixed-length (36 chars) so truncation shouldn't happen in
	// practice, but verify it's still safe.
	longUID := strings.Repeat("x", 50)
	longName := sandboxKubeconfigSecretName(longUID, "execution")
	if len(longName) > 63 {
		t.Fatalf("name exceeds 63 chars: %d", len(longName))
	}
	// Step discriminator must survive truncation.
	if !strings.Contains(longName, "-exe-") {
		t.Fatalf("step discriminator lost after truncation: %q", longName)
	}

	// Two steps of the same run must produce different names.
	analysisName := sandboxKubeconfigSecretName(longUID, "analysis")
	executionName := sandboxKubeconfigSecretName(longUID, "execution")
	if analysisName == executionName {
		t.Fatalf("name collision between steps: both = %q", analysisName)
	}
}

// ---------------------------------------------------------------------------
// spokeAccessForRun — ProxyURL extraction
// ---------------------------------------------------------------------------

func TestSpokeAccessForRun_ExtractsProxyURL(t *testing.T) {
	orig := newSpokeAccessFromConfig
	newSpokeAccessFromConfig = fakeNewSpokeAccess
	t.Cleanup(func() { newSpokeAccessFromConfig = orig })

	kubeconfig := []byte(`
apiVersion: v1
kind: Config
clusters:
- cluster:
    server: https://api.spoke.example.com:6443
    proxy-url: http://cluster-proxy.hub.svc:8090
  name: spoke
contexts:
- context:
    cluster: spoke
    user: spoke-user
  name: spoke
current-context: spoke
users:
- name: spoke-user
  user:
    token: test-token
`)

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "spoke-kubeconfig-mce-spoke",
			Namespace: testOperatorNS,
		},
		Data: map[string][]byte{kubeconfigKey: kubeconfig},
	}
	hubClient := fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(secret).Build()

	run := &agenticv1alpha1.AgenticRun{
		Spec: agenticv1alpha1.AgenticRunSpec{TargetCluster: "mce-spoke"},
	}

	sa, err := spokeAccessForRun(context.Background(), hubClient, run, testOperatorNS)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if sa.ProxyURL != "http://cluster-proxy.hub.svc:8090" {
		t.Fatalf("ProxyURL = %q, want http://cluster-proxy.hub.svc:8090", sa.ProxyURL)
	}
}

func TestSpokeAccessForRun_NoProxyURL(t *testing.T) {
	orig := newSpokeAccessFromConfig
	newSpokeAccessFromConfig = fakeNewSpokeAccess
	t.Cleanup(func() { newSpokeAccessFromConfig = orig })

	kubeconfig := []byte(`
apiVersion: v1
kind: Config
clusters:
- cluster:
    server: https://api.spoke.example.com:6443
  name: spoke
contexts:
- context:
    cluster: spoke
    user: spoke-user
  name: spoke
current-context: spoke
users:
- name: spoke-user
  user:
    token: test-token
`)

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "spoke-kubeconfig-direct-spoke",
			Namespace: testOperatorNS,
		},
		Data: map[string][]byte{kubeconfigKey: kubeconfig},
	}
	hubClient := fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(secret).Build()

	run := &agenticv1alpha1.AgenticRun{
		Spec: agenticv1alpha1.AgenticRunSpec{TargetCluster: "direct-spoke"},
	}

	sa, err := spokeAccessForRun(context.Background(), hubClient, run, testOperatorNS)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if sa.ProxyURL != "" {
		t.Fatalf("ProxyURL = %q, want empty", sa.ProxyURL)
	}
}

// contains is a simple helper.
func contains(s, substr string) bool {
	return len(s) >= len(substr) && searchString(s, substr)
}

func searchString(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}
