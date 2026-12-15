//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agenticv1alpha1 "github.com/openshift/lightspeed-agentic-operator/api/v1alpha1"
)

const (
	tenantRunLabel          = "agentic.openshift.io/run"
	tenantSecretName        = "ols-5154-required-secret"
	tenantUserName          = "ols-5154-tenant-user"
	tenantInertWait         = 20 * time.Second
	tenantInertPoll         = 1 * time.Second
	tenantRunName           = "ols-5154-tenant-run"
	tenantSuspendedRun      = "ols-5154-suspension-tenant-run"
	tenantNamespaceBase     = "ols-5154-tenant"
	tenantEditBinding       = "ols-5154-edit"
	tenantRunCreatorBinding = "ols-5154-agenticrun-creator"
	tenantRunCreatorRole    = "ols-5154-agenticrun-creator"
	tenantSecretTokenKey    = "token"

	alertsAdapterSAName        = "lightspeed-agentic-alerts-adapter"
	alertsAdapterRunName       = "ols-5154-alerts-adapter-flow"
	alertsAdapterRunWriterRole = "ols-5154-alerts-adapter-run-writer"
)

func TestNamespaceScope_AlertsAdapterRunCompletesInInstallNamespace(t *testing.T) {
	c := newClient(t)
	ctx := context.Background()
	if err := deleteSuspensionConfig(ctx, c); err != nil {
		t.Fatalf("prepare AgenticOLSConfig: %v", err)
	}
	setupAlertsAdapterRunWriter(t, c)
	adapterClient := newTenantClient(t, alertsAdapterUsername())

	run := createAdapterInstallNamespaceRun(t, c, adapterClient, alertsAdapterRunName)
	t.Logf("alerts adapter AgenticRun created: %s/%s", testNS, run.Name)

	t.Log("Waiting for phase: Proposed (analysis complete)")
	waitForPhase(t, c, run.Name, agenticv1alpha1.AgenticRunPhaseProposed)

	t.Log("Approving execution with option 0")
	approveExecution(t, c, run.Name, 0)

	t.Log("Waiting for phase: Verifying (execution complete)")
	waitForPhase(t, c, run.Name, agenticv1alpha1.AgenticRunPhaseVerifying)

	t.Log("Approving verification")
	approveVerification(t, c, run.Name)

	t.Log("Waiting for phase: Completed (verification complete)")
	waitForPhase(t, c, run.Name, agenticv1alpha1.AgenticRunPhaseCompleted)
}

func TestNamespaceScope_TenantAgenticRunStaysInert(t *testing.T) {
	c := newClient(t)
	ctx := context.Background()
	if err := deleteSuspensionConfig(ctx, c); err != nil {
		t.Fatalf("prepare AgenticOLSConfig: %v", err)
	}
	tenantNS := setupTenantNamespace(t, c)
	tenantClient := newTenantClient(t, tenantUserName)

	run := createTenantRun(t, tenantClient, tenantNS, tenantRunName)

	assertTenantRunListedAllNamespaces(t, c, run)
	assertTenantRunRemainsInert(t, c, tenantNS, run.Name, tenantInertWait)
}

func TestNamespaceScope_SuspensionIgnoresTenantRuns(t *testing.T) {
	c := newClient(t)
	ctx := context.Background()
	if err := deleteSuspensionConfig(ctx, c); err != nil {
		t.Fatalf("prepare AgenticOLSConfig: %v", err)
	}
	tenantNS := setupTenantNamespace(t, c)
	tenantClient := newTenantClient(t, tenantUserName)

	run := createTenantRun(t, tenantClient, tenantNS, tenantSuspendedRun)
	assertTenantRunRemainsInert(t, c, tenantNS, run.Name, 5*time.Second)

	t.Cleanup(func() { cleanupSuspensionConfig(t, c) })

	config := &agenticv1alpha1.AgenticOLSConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
		Spec:       agenticv1alpha1.AgenticOLSConfigSpec{Suspended: true},
	}
	if err := c.Create(ctx, config); err != nil {
		t.Fatalf("create AgenticOLSConfig: %v", err)
	}

	waitForConfigOutcome(t, c, "AdminActivated", metav1.ConditionTrue)
	assertTenantRunHasNoStoppingMarker(t, c, tenantNS, run.Name)
	assertTenantRunRemainsInert(t, c, tenantNS, run.Name, 5*time.Second)
}

func setupAlertsAdapterRunWriter(t *testing.T, c client.Client) {
	t.Helper()
	ctx := context.Background()

	role := &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: alertsAdapterRunWriterRole, Namespace: testNS},
		Rules: []rbacv1.PolicyRule{{
			APIGroups: []string{"agentic.openshift.io"},
			Resources: []string{"agenticruns"},
			Verbs:     []string{"create", "get", "list", "watch"},
		}},
	}
	cleanup(t, c, role)
	if err := c.Create(ctx, role); err != nil {
		t.Fatalf("create alerts adapter run-writer Role %s/%s: %v", testNS, alertsAdapterRunWriterRole, err)
	}
	t.Cleanup(func() { cleanup(t, c, role) })

	binding := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: alertsAdapterRunWriterRole, Namespace: testNS},
		RoleRef: rbacv1.RoleRef{
			APIGroup: rbacv1.GroupName,
			Kind:     "Role",
			Name:     alertsAdapterRunWriterRole,
		},
		Subjects: []rbacv1.Subject{{
			Kind:      rbacv1.ServiceAccountKind,
			Name:      alertsAdapterSAName,
			Namespace: alertsAdapterNamespace(),
		}},
	}
	cleanup(t, c, binding)
	if err := c.Create(ctx, binding); err != nil {
		t.Fatalf("create alerts adapter run-writer RoleBinding %s/%s: %v", testNS, alertsAdapterRunWriterRole, err)
	}
	t.Cleanup(func() { cleanup(t, c, binding) })
}

func createAdapterInstallNamespaceRun(t *testing.T, adminClient, adapterClient client.Client, name string) *agenticv1alpha1.AgenticRun {
	t.Helper()
	ctx := context.Background()
	run := adapterWorkflowAgenticRun(name)
	cleanup(t, adminClient, &agenticv1alpha1.AgenticRun{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNS}})
	cleanup(t, adminClient, &agenticv1alpha1.AgenticRunApproval{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNS}})
	if err := adapterClient.Create(ctx, run); err != nil {
		t.Fatalf("alerts adapter create install-namespace AgenticRun %s/%s: %v", testNS, name, err)
	}
	t.Cleanup(func() { cleanup(t, adminClient, run) })
	return run
}

func adapterWorkflowAgenticRun(name string) *agenticv1alpha1.AgenticRun {
	return &agenticv1alpha1.AgenticRun{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNS},
		Spec: agenticv1alpha1.AgenticRunSpec{
			Request:      "OLS-5154 alerts adapter install namespace run should complete full workflow",
			Tools:        agenticv1alpha1.ToolsSpec{Skills: []agenticv1alpha1.SkillsSource{{Image: "quay.io/openshift-lightspeed/ols-qe:lightspeed-mock-agent", Paths: []string{"/skills"}}}},
			Analysis:     agenticv1alpha1.AgenticRunStep{Agent: "e2e-agent"},
			Execution:    agenticv1alpha1.AgenticRunStep{Agent: "e2e-agent"},
			Verification: agenticv1alpha1.AgenticRunStep{Agent: "e2e-agent"},
		},
	}
}

func alertsAdapterNamespace() string {
	return suspensionOperatorNamespace()
}

func alertsAdapterUsername() string {
	return "system:serviceaccount:" + alertsAdapterNamespace() + ":" + alertsAdapterSAName
}

func setupTenantNamespace(t *testing.T, c client.Client) string {
	t.Helper()
	ctx := context.Background()
	namespace := tenantNamespaceName(t)
	cleanupTenantNamespace(t, c, namespace)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
	if err := c.Create(ctx, ns); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create tenant namespace %s: %v", namespace, err)
	}
	t.Cleanup(func() { cleanupTenantNamespace(t, c, namespace) })

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: tenantSecretName, Namespace: namespace},
		StringData: map[string]string{
			tenantSecretTokenKey: "tenant-secret-value",
		},
	}
	if err := c.Create(ctx, secret); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create tenant Secret %s/%s: %v", namespace, tenantSecretName, err)
	}

	// Konflux e2e uses static make install/make deploy rather than OLM, so the
	// built-in edit role does not receive OLMv0 aggregated AgenticRun rules in
	// this environment. Add the minimal tenant permission needed to create the
	// foreign AgenticRun and exercise controller namespace isolation.
	runCreatorRole := &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: tenantRunCreatorRole, Namespace: namespace},
		Rules: []rbacv1.PolicyRule{{
			APIGroups: []string{"agentic.openshift.io"},
			Resources: []string{"agenticruns"},
			Verbs:     []string{"create", "get", "list", "watch"},
		}},
	}
	if err := c.Create(ctx, runCreatorRole); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create tenant AgenticRun creator Role %s/%s: %v", namespace, tenantRunCreatorRole, err)
	}

	runCreatorBinding := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: tenantRunCreatorBinding, Namespace: namespace},
		RoleRef: rbacv1.RoleRef{
			APIGroup: rbacv1.GroupName,
			Kind:     "Role",
			Name:     tenantRunCreatorRole,
		},
		Subjects: []rbacv1.Subject{{
			APIGroup: rbacv1.GroupName,
			Kind:     rbacv1.UserKind,
			Name:     tenantUserName,
		}},
	}
	if err := c.Create(ctx, runCreatorBinding); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create tenant AgenticRun creator RoleBinding %s/%s: %v", namespace, tenantRunCreatorBinding, err)
	}

	binding := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: tenantEditBinding, Namespace: namespace},
		RoleRef: rbacv1.RoleRef{
			APIGroup: rbacv1.GroupName,
			Kind:     "ClusterRole",
			Name:     "edit",
		},
		Subjects: []rbacv1.Subject{{
			APIGroup: rbacv1.GroupName,
			Kind:     rbacv1.UserKind,
			Name:     tenantUserName,
		}},
	}
	if err := c.Create(ctx, binding); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create tenant edit RoleBinding %s/%s: %v", namespace, tenantEditBinding, err)
	}

	return namespace
}

func tenantNamespaceName(t *testing.T) string {
	t.Helper()
	name := strings.ToLower(t.Name())
	name = strings.NewReplacer("_", "-", "/", "-").Replace(name)
	if len(name) > 35 {
		name = name[len(name)-35:]
	}
	return fmt.Sprintf("%s-%s", tenantNamespaceBase, name)
}

func newTenantClient(t *testing.T, username string) client.Client {
	t.Helper()
	cfg, err := buildTenantClientConfig(username)
	if err != nil {
		t.Fatalf("build tenant client config: %v", err)
	}
	c, err := client.New(cfg, client.Options{Scheme: schemeForTenantClient(t)})
	if err != nil {
		t.Fatalf("create tenant client: %v", err)
	}
	return c
}

func buildTenantClientConfig(username string) (*rest.Config, error) {
	kubeconfig := os.Getenv("KUBECONFIG")
	if kubeconfig == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("resolve home directory for kubeconfig: %w", err)
		}
		kubeconfig = filepath.Join(home, ".kube", "config")
	}
	cfg, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		return nil, fmt.Errorf("build kubeconfig: %w", err)
	}
	cfg.Impersonate.UserName = username
	if username == alertsAdapterUsername() {
		cfg.Impersonate.Groups = []string{
			"system:serviceaccounts",
			"system:serviceaccounts:" + alertsAdapterNamespace(),
			"system:authenticated",
		}
	}
	cfg.QPS = 0
	cfg.Burst = 0
	cfg.RateLimiter = nil
	return cfg, nil
}

func schemeForTenantClient(t *testing.T) *runtime.Scheme {
	t.Helper()
	c, err := buildClient()
	if err != nil {
		t.Fatalf("build scheme source client: %v", err)
	}
	return c.Scheme()
}

func createTenantRun(t *testing.T, c client.Client, namespace, name string) *agenticv1alpha1.AgenticRun {
	t.Helper()
	ctx := context.Background()
	run := tenantAgenticRun(namespace, name)
	if err := c.Create(ctx, run); err != nil {
		t.Fatalf("create tenant AgenticRun %s/%s: %v", namespace, name, err)
	}
	return run
}

func tenantAgenticRun(namespace, name string) *agenticv1alpha1.AgenticRun {
	return &agenticv1alpha1.AgenticRun{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: agenticv1alpha1.AgenticRunSpec{
			Request: "OLS-5154 tenant namespace run should remain inert",
			Tools: agenticv1alpha1.ToolsSpec{
				RequiredSecrets: []agenticv1alpha1.SecretRequirement{{
					Name:        tenantSecretName,
					Description: "tenant-scoped secret used to prove requiredSecrets do not trigger reconciliation outside the install namespace",
					MountAs: agenticv1alpha1.SecretMountSpec{
						Type:   agenticv1alpha1.SecretMountEnvVar,
						EnvVar: agenticv1alpha1.SecretMountEnvVarConfig{Name: "OLS_5154_TOKEN"},
					},
				}},
			},
			Analysis: agenticv1alpha1.AgenticRunStep{Agent: "e2e-agent"},
		},
	}
}

func assertTenantRunListedAllNamespaces(t *testing.T, c client.Client, want *agenticv1alpha1.AgenticRun) {
	t.Helper()
	ctx := context.Background()
	var runs agenticv1alpha1.AgenticRunList
	if err := c.List(ctx, &runs); err != nil {
		t.Fatalf("list AgenticRuns across namespaces: %v", err)
	}
	for i := range runs.Items {
		got := &runs.Items[i]
		if got.Namespace == want.Namespace && got.Name == want.Name && got.UID == want.UID {
			return
		}
	}
	t.Fatalf("tenant AgenticRun %s/%s uid=%s not listed by all-namespaces list", want.Namespace, want.Name, want.UID)
}

func assertTenantRunRemainsInert(t *testing.T, c client.Client, namespace, name string, duration time.Duration) {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(duration)
	for {
		assertTenantRunInertOnce(t, c, namespace, name)
		if !time.Now().Before(deadline) {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("context cancelled while checking tenant run inertia: %v", ctx.Err())
		case <-time.After(tenantInertPoll):
		}
	}
}

func assertTenantRunInertOnce(t *testing.T, c client.Client, namespace, name string) {
	t.Helper()
	ctx := context.Background()
	var run agenticv1alpha1.AgenticRun
	if err := c.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, &run); err != nil {
		t.Fatalf("get tenant AgenticRun %s/%s: %v", namespace, name, err)
	}
	if len(run.Finalizers) != 0 {
		t.Fatalf("tenant AgenticRun %s/%s finalizers = %v, want none", namespace, name, run.Finalizers)
	}
	if len(run.Status.Conditions) != 0 {
		t.Fatalf("tenant AgenticRun %s/%s conditions = %v, want none", namespace, name, run.Status.Conditions)
	}
	assertTenantRunHasNoApproval(t, c, namespace, name)
	assertNoRunLabelledPods(t, c, run.UID)
	assertNoRunLabelledRBAC(t, c, run.UID)
}

func assertTenantRunHasNoStoppingMarker(t *testing.T, c client.Client, namespace, name string) {
	t.Helper()
	ctx := context.Background()
	var run agenticv1alpha1.AgenticRun
	if err := c.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, &run); err != nil {
		t.Fatalf("get tenant AgenticRun after suspension %s/%s: %v", namespace, name, err)
	}
	if marker := meta.FindStatusCondition(run.Status.Conditions, agenticv1alpha1.AgenticRunConditionStopping); marker != nil {
		t.Fatalf("tenant AgenticRun %s/%s received Stopping marker: %+v", namespace, name, marker)
	}
}

func assertTenantRunHasNoApproval(t *testing.T, c client.Client, namespace, name string) {
	t.Helper()
	ctx := context.Background()
	var approval agenticv1alpha1.AgenticRunApproval
	if err := c.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, &approval); err != nil {
		if apierrors.IsNotFound(err) {
			return
		}
		t.Fatalf("get tenant AgenticRunApproval %s/%s: %v", namespace, name, err)
	}
	t.Fatalf("tenant AgenticRunApproval %s/%s exists, want none", namespace, name)
}

func assertNoRunLabelledPods(t *testing.T, c client.Client, runUID types.UID) {
	t.Helper()
	ctx := context.Background()
	var pods corev1.PodList
	if err := c.List(ctx, &pods, client.MatchingLabels{tenantRunLabel: string(runUID)}); err != nil {
		t.Fatalf("list Pods for tenant run uid=%s: %v", runUID, err)
	}
	if len(pods.Items) != 0 {
		t.Fatalf("tenant run uid=%s has labelled Pods, want none: %s", runUID, objectNames(pods.Items))
	}
}

func assertNoRunLabelledRBAC(t *testing.T, c client.Client, runUID types.UID) {
	t.Helper()
	ctx := context.Background()
	label := client.MatchingLabels{tenantRunLabel: string(runUID)}

	var roles rbacv1.RoleList
	if err := c.List(ctx, &roles, label); err != nil {
		t.Fatalf("list Roles for tenant run uid=%s: %v", runUID, err)
	}
	if len(roles.Items) != 0 {
		t.Fatalf("tenant run uid=%s has labelled Roles, want none: %s", runUID, objectNames(roles.Items))
	}

	var roleBindings rbacv1.RoleBindingList
	if err := c.List(ctx, &roleBindings, label); err != nil {
		t.Fatalf("list RoleBindings for tenant run uid=%s: %v", runUID, err)
	}
	if len(roleBindings.Items) != 0 {
		t.Fatalf("tenant run uid=%s has labelled RoleBindings, want none: %s", runUID, objectNames(roleBindings.Items))
	}

	var clusterRoles rbacv1.ClusterRoleList
	if err := c.List(ctx, &clusterRoles, label); err != nil {
		t.Fatalf("list ClusterRoles for tenant run uid=%s: %v", runUID, err)
	}
	if len(clusterRoles.Items) != 0 {
		t.Fatalf("tenant run uid=%s has labelled ClusterRoles, want none: %s", runUID, objectNames(clusterRoles.Items))
	}

	var clusterRoleBindings rbacv1.ClusterRoleBindingList
	if err := c.List(ctx, &clusterRoleBindings, label); err != nil {
		t.Fatalf("list ClusterRoleBindings for tenant run uid=%s: %v", runUID, err)
	}
	if len(clusterRoleBindings.Items) != 0 {
		t.Fatalf("tenant run uid=%s has labelled ClusterRoleBindings, want none: %s", runUID, objectNames(clusterRoleBindings.Items))
	}
}

func cleanupTenantNamespace(t *testing.T, c client.Client, namespace string) {
	t.Helper()
	ctx := context.Background()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
	if err := c.Delete(ctx, ns); err != nil && !apierrors.IsNotFound(err) {
		t.Errorf("delete tenant namespace %s: %v", namespace, err)
		return
	}
	if err := wait.PollUntilContextTimeout(ctx, tenantInertPoll, cleanupTimeout, true, func(ctx context.Context) (bool, error) {
		var current corev1.Namespace
		if err := c.Get(ctx, types.NamespacedName{Name: namespace}, &current); err != nil {
			return apierrors.IsNotFound(err), nil
		}
		return false, nil
	}); err != nil {
		t.Errorf("wait for tenant namespace %s cleanup: %v", namespace, err)
	}
}

func objectNames[T any](items []T) string {
	parts := make([]string, 0, len(items))
	for i := range items {
		accessor, err := meta.Accessor(&items[i])
		if err != nil {
			parts = append(parts, fmt.Sprintf("%T[%d]", items[i], i))
			continue
		}
		if ns := accessor.GetNamespace(); ns != "" {
			parts = append(parts, ns+"/"+accessor.GetName())
		} else {
			parts = append(parts, accessor.GetName())
		}
	}
	return strings.Join(parts, ",")
}
