package bpfmanoperator

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/bpfman/bpfman-operator/apis/v1alpha1"
	"github.com/bpfman/bpfman-operator/internal"
)

// discoveryFailingMapper reports a discovery error for every lookup, as a
// transient API server failure would.
type discoveryFailingMapper struct {
	meta.RESTMapper
}

func (discoveryFailingMapper) RESTMapping(schema.GroupKind, ...string) (*meta.RESTMapping, error) {
	return nil, errors.New("connection refused")
}

func TestPlacementPolicyAPIServed(t *testing.T) {
	gk := schema.GroupKind{Group: "admissionregistration.k8s.io", Kind: "ValidatingAdmissionPolicy"}

	absent := meta.NewDefaultRESTMapper(nil)
	served, err := placementPolicyAPIServed(absent)
	if err != nil {
		t.Fatalf("absent API: unexpected error %v", err)
	}
	if served {
		t.Errorf("API reported as served when the mapper has no ValidatingAdmissionPolicy")
	}

	present := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Group: gk.Group, Version: "v1"}})
	present.Add(gk.WithVersion("v1"), meta.RESTScopeRoot)
	served, err = placementPolicyAPIServed(present)
	if err != nil {
		t.Fatalf("present API: unexpected error %v", err)
	}
	if !served {
		t.Errorf("API reported as absent when the mapper serves ValidatingAdmissionPolicy")
	}
}

func TestPlacementPolicyAPIServedPropagatesDiscoveryError(t *testing.T) {
	// A discovery failure is not evidence that the API is absent. Reporting
	// absence here would skip the policy without a retry.
	served, err := placementPolicyAPIServed(discoveryFailingMapper{meta.NewDefaultRESTMapper(nil)})
	if err == nil {
		t.Fatalf("expected discovery error to be returned, got served=%v", served)
	}
	if served {
		t.Errorf("served = true alongside a discovery error")
	}
}

func testBpfApplicationCRDRef() metav1.OwnerReference {
	return metav1.OwnerReference{
		APIVersion: apiextensionsv1.SchemeGroupVersion.String(),
		Kind:       "CustomResourceDefinition",
		Name:       bpfApplicationCRDName,
		UID:        "crd-uid",
	}
}

func TestDesiredPlacementObjectsOwnedWithoutBlockingDeletion(t *testing.T) {
	ref := testBpfApplicationCRDRef()
	policy := desiredPlacementPolicy(ref)
	binding := desiredPlacementBinding(ref)

	for kind, refs := range map[string][]metav1.OwnerReference{
		"policy":  policy.OwnerReferences,
		"binding": binding.OwnerReferences,
	} {
		if len(refs) != 1 {
			t.Fatalf("%s: want one owner reference, got %+v", kind, refs)
		}
		got := refs[0]
		if got.Kind != "CustomResourceDefinition" || got.Name != bpfApplicationCRDName || got.UID != ref.UID {
			t.Errorf("%s owner = %+v, want the BpfApplication CRD", kind, got)
		}
		if got.Controller != nil || got.BlockOwnerDeletion != nil {
			t.Errorf("%s owner sets controller or blockOwnerDeletion, which needs extra RBAC: %+v", kind, got)
		}
	}
}

func TestDesiredPlacementPolicyMatchesDesign(t *testing.T) {
	policy := desiredPlacementPolicy(testBpfApplicationCRDRef())

	if policy.Spec.Validations[0].Expression != placementPolicyExpression {
		t.Errorf("validation expression does not match the shipped expression")
	}
	if len(policy.Spec.Variables) != 1 || policy.Spec.Variables[0].Name != metadataOnlyUpdateVariable {
		t.Errorf("metadata-only update variable missing: %+v", policy.Spec.Variables)
	}
	ops := policy.Spec.MatchConstraints.ResourceRules[0].Operations
	if len(ops) != 2 || ops[0] != admissionregistrationv1.Create || ops[1] != admissionregistrationv1.Update {
		t.Errorf("operations = %v, want [CREATE UPDATE]; DELETE must stay unguarded", ops)
	}
}

func TestPlacementPolicyYAMLMatchesShipped(t *testing.T) {
	f, err := os.Open("../../config/vap/bpfapplication-placement.yaml")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := f.Close(); err != nil {
			t.Errorf("close shipped policy: %v", err)
		}
	})

	dec := k8syaml.NewYAMLOrJSONDecoder(f, 4096)
	var shippedPolicy admissionregistrationv1.ValidatingAdmissionPolicy
	if err := dec.Decode(&shippedPolicy); err != nil {
		t.Fatalf("decode policy: %v", err)
	}
	var shippedBinding admissionregistrationv1.ValidatingAdmissionPolicyBinding
	if err := dec.Decode(&shippedBinding); err != nil {
		t.Fatalf("decode binding: %v", err)
	}

	if shippedPolicy.Name != placementPolicyName {
		t.Errorf("config/vap policy is named %q, want %q", shippedPolicy.Name, placementPolicyName)
	}
	if shippedBinding.Name != placementPolicyName {
		t.Errorf("config/vap binding is named %q, want %q", shippedBinding.Name, placementPolicyName)
	}
	ref := testBpfApplicationCRDRef()
	if !equality.Semantic.DeepEqual(shippedPolicy.Spec, desiredPlacementPolicy(ref).Spec) {
		t.Errorf("config/vap policy spec differs from the operator's desired spec")
	}
	if !equality.Semantic.DeepEqual(shippedBinding.Spec, desiredPlacementBinding(ref).Spec) {
		t.Errorf("config/vap binding spec differs from the operator's desired spec")
	}
}

// envtestClient starts a real kube-apiserver with the operator's CRDs and
// returns a client for it. The test is skipped unless KUBEBUILDER_ASSETS is set.
func envtestClient(t *testing.T) client.Client {
	t.Helper()
	c, _ := envtestClientAndConfig(t)
	return c
}

// envtestClientAndConfig is envtestClient, also returning the REST config so a
// test can build a client for another user.
func envtestClientAndConfig(t *testing.T) (client.Client, *rest.Config) {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS not set; skipping envtest placement policy tests")
	}
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
		// A fresh API server only. Without this, USE_EXISTING_CLUSTER=true would
		// point these tests at a live cluster and the deletes below would run there.
		UseExistingCluster: ptrTo(false),
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Errorf("stop envtest: %v", err)
		}
	})
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("start envtest: %v", err)
	}

	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		clientgoscheme.AddToScheme,
		apiextensionsv1.AddToScheme,
		v1alpha1.AddToScheme,
	} {
		if err := add(s); err != nil {
			t.Fatal(err)
		}
	}
	c, err := client.New(cfg, client.Options{Scheme: s})
	if err != nil {
		t.Fatal(err)
	}
	return c, cfg
}

func createNamespace(t *testing.T, c client.Client, name string, labels map[string]string) {
	t.Helper()
	ns := &unstructured.Unstructured{}
	ns.SetAPIVersion("v1")
	ns.SetKind("Namespace")
	ns.SetName(name)
	ns.SetLabels(labels)
	if err := c.Create(context.Background(), ns); err != nil {
		t.Fatalf("create namespace %s: %v", name, err)
	}
}

// bpfApplicationManifest is a minimal valid BpfApplication (an XDP pass program
// from a public image), used as the payload for admission checks.
func bpfApplicationManifest(namespace, name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "bpfman.io/v1alpha1",
		"kind":       "BpfApplication",
		"metadata":   map[string]interface{}{"name": name, "namespace": namespace},
		"spec": map[string]interface{}{
			"nodeSelector": map[string]interface{}{},
			"byteCode": map[string]interface{}{
				"image": map[string]interface{}{"url": "quay.io/bpfman-bytecode/xdp_pass:latest"},
			},
			"programs": []interface{}{
				map[string]interface{}{
					"name": "pass",
					"type": "XDP",
					"xdp":  map[string]interface{}{"links": []interface{}{}},
				},
			},
		},
	}}
	return u
}

func TestPlacementPolicyEnvtest(t *testing.T) {
	c := envtestClient(t)
	ctx := context.Background()

	t.Run("applies the policy and binding owned by the BpfApplication CRD", func(t *testing.T) {
		if err := ensurePlacementPolicy(ctx, c); err != nil {
			t.Fatalf("ensurePlacementPolicy: %v", err)
		}
		policy := &admissionregistrationv1.ValidatingAdmissionPolicy{}
		if err := c.Get(ctx, client.ObjectKey{Name: placementPolicyName}, policy); err != nil {
			t.Fatalf("get policy: %v", err)
		}
		if len(policy.OwnerReferences) != 1 || policy.OwnerReferences[0].Kind != "CustomResourceDefinition" {
			t.Errorf("policy owner references = %+v", policy.OwnerReferences)
		}
		binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
		if err := c.Get(ctx, client.ObjectKey{Name: placementPolicyName}, binding); err != nil {
			t.Fatalf("get binding: %v", err)
		}
	})

	t.Run("second apply writes nothing", func(t *testing.T) {
		if err := ensurePlacementPolicy(ctx, c); err != nil {
			t.Fatalf("first apply: %v", err)
		}
		before := &admissionregistrationv1.ValidatingAdmissionPolicy{}
		if err := c.Get(ctx, client.ObjectKey{Name: placementPolicyName}, before); err != nil {
			t.Fatal(err)
		}
		if err := ensurePlacementPolicy(ctx, c); err != nil {
			t.Fatalf("second apply: %v", err)
		}
		after := &admissionregistrationv1.ValidatingAdmissionPolicy{}
		if err := c.Get(ctx, client.ObjectKey{Name: placementPolicyName}, after); err != nil {
			t.Fatal(err)
		}
		if after.ResourceVersion != before.ResourceVersion {
			t.Errorf("resourceVersion changed on an idempotent apply: %s -> %s", before.ResourceVersion, after.ResourceVersion)
		}
	})

	t.Run("restores the shipped expression after another manager rewrites it", func(t *testing.T) {
		if err := ensurePlacementPolicy(ctx, c); err != nil {
			t.Fatalf("ensurePlacementPolicy: %v", err)
		}
		// Another field manager rewrites the expression.
		policy := &admissionregistrationv1.ValidatingAdmissionPolicy{}
		if err := c.Get(ctx, client.ObjectKey{Name: placementPolicyName}, policy); err != nil {
			t.Fatal(err)
		}
		policy.Spec.Validations[0].Expression = "request.namespace in ['approved_namespace']"
		if err := c.Update(ctx, policy, client.FieldOwner("other-manager")); err != nil {
			t.Fatalf("rewrite policy as another manager: %v", err)
		}

		if err := ensurePlacementPolicy(ctx, c); err != nil {
			t.Fatalf("ensurePlacementPolicy: %v", err)
		}
		if err := c.Get(ctx, client.ObjectKey{Name: placementPolicyName}, policy); err != nil {
			t.Fatal(err)
		}
		if policy.Spec.Validations[0].Expression != placementPolicyExpression {
			t.Errorf("expression from the other manager was not restored")
		}
	})

	t.Run("admits creates only in labelled namespaces", func(t *testing.T) {
		if err := ensurePlacementPolicy(ctx, c); err != nil {
			t.Fatalf("ensurePlacementPolicy: %v", err)
		}
		createNamespace(t, c, "placement-unlabelled", nil)
		createNamespace(t, c, "placement-labelled", map[string]string{allowNamespacedAppsLabel: "true"})
		waitForPlacementPolicy(t, c, "placement-unlabelled")

		if err := c.Create(ctx, bpfApplicationManifest("placement-unlabelled", "probe")); err == nil {
			t.Errorf("create in unlabelled namespace was admitted")
		}
		if err := c.Create(ctx, bpfApplicationManifest("placement-labelled", "probe")); err != nil {
			t.Errorf("create in labelled namespace was denied: %v", err)
		}
	})

	t.Run("denies spec changes in unlabelled namespaces but admits metadata-only updates and deletes", func(t *testing.T) {
		if err := ensurePlacementPolicy(ctx, c); err != nil {
			t.Fatalf("ensurePlacementPolicy: %v", err)
		}
		// The application was created in a labelled namespace before the label was removed.
		createNamespace(t, c, "placement-relabelled", map[string]string{allowNamespacedAppsLabel: "true"})
		app := bpfApplicationManifest("placement-relabelled", "existing")
		if err := c.Create(ctx, app); err != nil {
			t.Fatalf("create: %v", err)
		}
		ns := &unstructured.Unstructured{}
		ns.SetAPIVersion("v1")
		ns.SetKind("Namespace")
		if err := c.Get(ctx, client.ObjectKey{Name: "placement-relabelled"}, ns); err != nil {
			t.Fatal(err)
		}
		ns.SetLabels(nil)
		if err := c.Update(ctx, ns); err != nil {
			t.Fatalf("remove label: %v", err)
		}
		waitForPlacementPolicy(t, c, "placement-relabelled")

		current := &unstructured.Unstructured{}
		current.SetAPIVersion("bpfman.io/v1alpha1")
		current.SetKind("BpfApplication")
		if err := c.Get(ctx, client.ObjectKey{Namespace: "placement-relabelled", Name: "existing"}, current); err != nil {
			t.Fatal(err)
		}

		spec := current.DeepCopy()
		if err := unstructured.SetNestedField(spec.Object, "quay.io/bpfman-bytecode/other:latest", "spec", "byteCode", "image", "url"); err != nil {
			t.Fatal(err)
		}
		if err := c.Update(ctx, spec); err == nil {
			t.Errorf("spec change in an unlabelled namespace was admitted")
		}

		// Finalizer changes are the metadata-only updates the operator makes.
		finalized := current.DeepCopy()
		finalized.SetFinalizers([]string{"bpfman.io/probe"})
		if err := c.Update(ctx, finalized); err != nil {
			t.Errorf("finalizer-only update in an unlabelled namespace was denied: %v", err)
		}

		// A label change is not metadata-only under the policy, so it is denied.
		relabelled := finalized.DeepCopy()
		relabelled.SetLabels(map[string]string{"probe": "1"})
		if err := c.Update(ctx, relabelled); err == nil {
			t.Errorf("label change in an unlabelled namespace was admitted")
		}

		if err := c.Delete(ctx, finalized); err != nil {
			t.Errorf("delete in an unlabelled namespace was denied: %v", err)
		}
	})
}

// TestPlacementPolicyFinalizerEnvtest drives the operator's finalizer removal
// through the typed controller path. The application is created with the
// finalizer and the explicit empty xdp.links that the test fixture uses. The
// typed read serialises xdp as xdp: {}, which differs from the stored spec, so
// a full-object Update is denied after the namespace loses its label.
func TestPlacementPolicyFinalizerEnvtest(t *testing.T) {
	c := envtestClient(t)
	ctx := context.Background()

	if err := ensurePlacementPolicy(ctx, c); err != nil {
		t.Fatalf("ensurePlacementPolicy: %v", err)
	}
	createNamespace(t, c, "placement-finalizer", map[string]string{allowNamespacedAppsLabel: "true"})
	app := bpfApplicationManifest("placement-finalizer", "finalized")
	app.SetFinalizers([]string{internal.BpfmanOperatorFinalizer})
	if err := c.Create(ctx, app); err != nil {
		t.Fatalf("create: %v", err)
	}

	ns := &unstructured.Unstructured{}
	ns.SetAPIVersion("v1")
	ns.SetKind("Namespace")
	if err := c.Get(ctx, client.ObjectKey{Name: "placement-finalizer"}, ns); err != nil {
		t.Fatal(err)
	}
	ns.SetLabels(nil)
	if err := c.Update(ctx, ns); err != nil {
		t.Fatalf("remove label: %v", err)
	}
	waitForPlacementPolicy(t, c, "placement-finalizer")

	if err := c.Delete(ctx, bpfApplicationManifest("placement-finalizer", "finalized")); err != nil {
		t.Fatalf("delete: %v", err)
	}
	typed := &v1alpha1.BpfApplication{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: "placement-finalizer", Name: "finalized"}, typed); err != nil {
		t.Fatalf("get typed after delete: %v", err)
	}
	// Without the finalizer persisted, the delete removes the object at once and
	// the removal below tests nothing.
	if typed.DeletionTimestamp == nil || !controllerutil.ContainsFinalizer(typed, internal.BpfmanOperatorFinalizer) {
		t.Fatalf("application is not terminating with the operator finalizer; deletionTimestamp=%v finalizers=%v",
			typed.DeletionTimestamp, typed.Finalizers)
	}

	rc := ReconcilerCommon[v1alpha1.ClusterBpfApplicationState, v1alpha1.ClusterBpfApplicationStateList]{
		Client: c,
		Logger: logr.Discard(),
	}
	res, err := rc.removeFinalizer(ctx, typed, internal.BpfmanOperatorFinalizer)
	if err != nil {
		t.Fatalf("remove finalizer: %v", err)
	}
	if res.RequeueAfter != 0 {
		t.Fatalf("remove finalizer requeued; the application would be stuck terminating")
	}
	gone := &v1alpha1.BpfApplication{}
	err = c.Get(ctx, client.ObjectKey{Namespace: "placement-finalizer", Name: "finalized"}, gone)
	if err == nil {
		t.Fatalf("application still exists after finalizer removal")
	} else if !apierrors.IsNotFound(err) {
		t.Fatalf("get after finalizer removal: %v", err)
	}
}

// TestPlacementPolicyRepairEnvtest checks that the operator restores the whole
// effective spec when another manager narrows the policy or binding. Server-side
// apply only resolves conflicts on fields the operator sets, so a field another
// manager adds would otherwise survive.
func TestPlacementPolicyRepairEnvtest(t *testing.T) {
	c := envtestClient(t)
	ctx := context.Background()

	if err := ensurePlacementPolicy(ctx, c); err != nil {
		t.Fatalf("ensurePlacementPolicy: %v", err)
	}

	policy := &admissionregistrationv1.ValidatingAdmissionPolicy{}
	if err := c.Get(ctx, client.ObjectKey{Name: placementPolicyName}, policy); err != nil {
		t.Fatal(err)
	}
	policy.Spec.MatchConditions = []admissionregistrationv1.MatchCondition{{
		Name:       "skip-everything",
		Expression: "false",
	}}
	if err := c.Update(ctx, policy, client.FieldOwner("other-manager")); err != nil {
		t.Fatalf("narrow policy: %v", err)
	}

	binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
	if err := c.Get(ctx, client.ObjectKey{Name: placementPolicyName}, binding); err != nil {
		t.Fatal(err)
	}
	binding.Spec.MatchResources = &admissionregistrationv1.MatchResources{
		NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"never": "matches"}},
	}
	if err := c.Update(ctx, binding, client.FieldOwner("other-manager")); err != nil {
		t.Fatalf("narrow binding: %v", err)
	}

	createNamespace(t, c, "placement-repair", nil)
	if err := ensurePlacementPolicy(ctx, c); err != nil {
		t.Fatalf("repair: %v", err)
	}
	gotPolicy := &admissionregistrationv1.ValidatingAdmissionPolicy{}
	if err := c.Get(ctx, client.ObjectKey{Name: placementPolicyName}, gotPolicy); err != nil {
		t.Fatalf("get policy after repair: %v", err)
	}
	if !equality.Semantic.DeepEqual(gotPolicy.Spec, desiredPlacementPolicy(testBpfApplicationCRDRef()).Spec) {
		t.Errorf("policy spec not repaired")
	}
	gotBinding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
	if err := c.Get(ctx, client.ObjectKey{Name: placementPolicyName}, gotBinding); err != nil {
		t.Fatalf("get binding after repair: %v", err)
	}
	if !equality.Semantic.DeepEqual(gotBinding.Spec, desiredPlacementBinding(testBpfApplicationCRDRef()).Spec) {
		t.Errorf("binding spec not repaired")
	}
	waitForPlacementPolicy(t, c, "placement-repair")
	if err := c.Create(ctx, bpfApplicationManifest("placement-repair", "probe")); err == nil {
		t.Errorf("create in unlabelled namespace was admitted after the operator repaired the policy")
	}
}

// TestPlacementPolicyRestrictedApplyEnvtest runs the placement write as a user
// bound only to the name-scoped grant the operator's role carries. The admin
// client used by the other cases does not exercise RBAC.
func TestPlacementPolicyRestrictedApplyEnvtest(t *testing.T) {
	admin, cfg := envtestClientAndConfig(t)
	ctx := context.Background()
	const user = "placement-operator-test"

	role := &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: user},
		Rules: []rbacv1.PolicyRule{
			{
				APIGroups:     []string{"admissionregistration.k8s.io"},
				Resources:     []string{"validatingadmissionpolicies", "validatingadmissionpolicybindings"},
				ResourceNames: []string{placementPolicyName},
				Verbs:         []string{"create", "delete", "get", "list", "patch", "watch"},
			},
			{
				APIGroups:     []string{"apiextensions.k8s.io"},
				Resources:     []string{"customresourcedefinitions"},
				ResourceNames: []string{"bpfapplications.bpfman.io"},
				Verbs:         []string{"get", "list", "watch"},
			},
		},
	}
	grant := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: user},
		RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: user},
		Subjects:   []rbacv1.Subject{{APIGroup: "rbac.authorization.k8s.io", Kind: "User", Name: user}},
	}
	for _, obj := range []client.Object{role, grant} {
		if err := admin.Create(ctx, obj); err != nil {
			t.Fatalf("create %T: %v", obj, err)
		}
	}

	restrictedCfg := rest.CopyConfig(cfg)
	restrictedCfg.Impersonate = rest.ImpersonationConfig{UserName: user}
	restricted, err := client.New(restrictedCfg, client.Options{Scheme: admin.Scheme()})
	if err != nil {
		t.Fatal(err)
	}

	if err := ensurePlacementPolicy(ctx, restricted); err != nil {
		t.Fatalf("ensurePlacementPolicy as the name-scoped operator: %v", err)
	}
	if err := admin.Get(ctx, client.ObjectKey{Name: placementPolicyName}, &admissionregistrationv1.ValidatingAdmissionPolicy{}); err != nil {
		t.Errorf("policy not installed: %v", err)
	}
	if err := admin.Get(ctx, client.ObjectKey{Name: placementPolicyName}, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}); err != nil {
		t.Errorf("binding not installed: %v", err)
	}
}

// TestConfigReconcilePlacementPolicyDespiteDaemonSetFailure checks that the
// placement policy is applied even when a later Config step fails. The standard
// DaemonSet manifest is missing, so that step fails on every reconcile.
func TestConfigReconcilePlacementPolicyDespiteDaemonSetFailure(t *testing.T) {
	c := envtestClient(t)
	ctx := context.Background()
	dsPath := filepath.Join(t.TempDir(), "missing-daemonset.yaml")

	config := &unstructured.Unstructured{}
	config.SetAPIVersion("bpfman.io/v1alpha1")
	config.SetKind("Config")
	config.SetName(internal.BpfmanConfigName)
	config.Object["spec"] = map[string]interface{}{
		"namespace":     "bpfman-config-test",
		"agent":         map[string]interface{}{"image": "example.invalid/agent:test", "healthProbePort": int64(8081)},
		"configuration": "bpfman-config-test",
		"daemon":        map[string]interface{}{"image": "example.invalid/daemon:test"},
	}
	ensureNamespace(t, c, "bpfman-config-test")
	if err := c.Create(ctx, config); err != nil {
		t.Fatalf("create Config: %v", err)
	}

	r := &BpfmanConfigReconciler{
		ClusterApplicationReconciler: ClusterApplicationReconciler{
			ReconcilerCommon: ReconcilerCommon[v1alpha1.ClusterBpfApplicationState, v1alpha1.ClusterBpfApplicationStateList]{
				Client: c,
				Scheme: c.Scheme(),
				Logger: logr.Discard(),
			},
		},
		BpfmanStandardDS: dsPath,
		CsiDriverDS:      resolveConfigPath(internal.BpfmanCsiDriverPath),
		vapSupported:     true,
	}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: internal.BpfmanConfigName}}

	// The first reconcile adds the Config finalizer and returns.
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("finalizer reconcile: %v", err)
	}
	_, err := r.Reconcile(ctx, req)
	if err == nil {
		t.Fatalf("reconcile with a missing DaemonSet manifest returned no error")
	}
	if !strings.Contains(err.Error(), dsPath) {
		t.Errorf("reconcile error does not name the missing manifest %q: %v", dsPath, err)
	}

	if err := c.Get(ctx, client.ObjectKey{Name: placementPolicyName}, &admissionregistrationv1.ValidatingAdmissionPolicy{}); err != nil {
		t.Errorf("placement policy not installed while the DaemonSet step failed: %v", err)
	}
	if err := c.Get(ctx, client.ObjectKey{Name: placementPolicyName}, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}); err != nil {
		t.Errorf("placement binding not installed while the DaemonSet step failed: %v", err)
	}
}

func TestPlacementPolicyTakeoverEnvtest(t *testing.T) {
	c := envtestClient(t)
	ctx := context.Background()

	t.Run("refuses to redirect an unrelated binding of the same name", func(t *testing.T) {
		if err := client.IgnoreNotFound(c.Delete(ctx, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: placementPolicyName}})); err != nil {
			t.Fatalf("delete: %v", err)
		}
		other := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
			ObjectMeta: metav1.ObjectMeta{Name: placementPolicyName},
			Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
				PolicyName:        "unrelated",
				ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
			},
		}
		if err := c.Create(ctx, other, client.FieldOwner("someone-else")); err != nil {
			t.Fatalf("create unrelated binding: %v", err)
		}

		if err := ensurePlacementPolicy(ctx, c); err == nil {
			t.Errorf("ensurePlacementPolicy took over an unrelated binding without error")
		}
		got := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
		if err := c.Get(ctx, client.ObjectKey{Name: placementPolicyName}, got); err != nil {
			t.Fatal(err)
		}
		if got.Spec.PolicyName != "unrelated" {
			t.Errorf("unrelated binding was redirected to %q", got.Spec.PolicyName)
		}
	})

	t.Run("adopts an object whose spec already matches", func(t *testing.T) {
		if err := client.IgnoreNotFound(c.Delete(ctx, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: placementPolicyName}})); err != nil {
			t.Fatalf("delete: %v", err)
		}
		if err := c.Create(ctx, desiredPlacementBinding(testBpfApplicationCRDRef()), client.FieldOwner("other-manager")); err != nil {
			t.Fatalf("create matching binding: %v", err)
		}
		if err := ensurePlacementPolicy(ctx, c); err != nil {
			t.Fatalf("adopt matching binding: %v", err)
		}
		got := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
		if err := c.Get(ctx, client.ObjectKey{Name: placementPolicyName}, got); err != nil {
			t.Fatal(err)
		}
		if len(got.OwnerReferences) != 1 || got.OwnerReferences[0].UID == "crd-uid" {
			t.Errorf("owner references after adoption = %+v; want one CRD reference with the live UID", got.OwnerReferences)
		}
	})

	t.Run("removes a legacy Config owner reference", func(t *testing.T) {
		if err := client.IgnoreNotFound(c.Delete(ctx, &admissionregistrationv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: placementPolicyName}})); err != nil {
			t.Fatalf("delete: %v", err)
		}
		legacy := desiredPlacementPolicy(metav1.OwnerReference{
			APIVersion: "bpfman.io/v1alpha1",
			Kind:       "Config",
			Name:       internal.BpfmanConfigName,
			UID:        "legacy-config-uid",
		})
		if err := c.Create(ctx, legacy, client.FieldOwner(placementPolicyFieldOwner)); err != nil {
			t.Fatalf("create legacy policy: %v", err)
		}
		if err := ensurePlacementPolicy(ctx, c); err != nil {
			t.Fatalf("ensurePlacementPolicy: %v", err)
		}
		got := &admissionregistrationv1.ValidatingAdmissionPolicy{}
		if err := c.Get(ctx, client.ObjectKey{Name: placementPolicyName}, got); err != nil {
			t.Fatal(err)
		}
		if len(got.OwnerReferences) != 1 || got.OwnerReferences[0].Kind != "CustomResourceDefinition" {
			t.Errorf("owner references after upgrade = %+v; want only the CRD", got.OwnerReferences)
		}
	})
}

func TestPlacementPolicyCollisionEnvtest(t *testing.T) {
	c := envtestClient(t)
	ctx := context.Background()
	resetPlacement := func(t *testing.T) {
		t.Helper()
		if err := client.IgnoreNotFound(c.Delete(ctx, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: placementPolicyName}})); err != nil {
			t.Fatalf("delete binding: %v", err)
		}
		if err := client.IgnoreNotFound(c.Delete(ctx, &admissionregistrationv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: placementPolicyName}})); err != nil {
			t.Fatalf("delete policy: %v", err)
		}
	}

	t.Run("refusal leaves an absent policy absent", func(t *testing.T) {
		resetPlacement(t)
		unrelated := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
			ObjectMeta: metav1.ObjectMeta{Name: placementPolicyName},
			Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
				PolicyName:        "unrelated",
				ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
			},
		}
		if err := c.Create(ctx, unrelated, client.FieldOwner("someone-else")); err != nil {
			t.Fatalf("create unrelated binding: %v", err)
		}
		if err := ensurePlacementPolicy(ctx, c); err == nil {
			t.Fatalf("ensurePlacementPolicy took over an unrelated binding without error")
		}
		err := c.Get(ctx, client.ObjectKey{Name: placementPolicyName}, &admissionregistrationv1.ValidatingAdmissionPolicy{})
		if !apierrors.IsNotFound(err) {
			t.Errorf("policy written during a refused collision; get err = %v", err)
		}
	})

	t.Run("refusal leaves an operator-managed policy unchanged", func(t *testing.T) {
		resetPlacement(t)
		if err := ensurePlacementPolicy(ctx, c); err != nil {
			t.Fatalf("initial ensure: %v", err)
		}
		pol := &admissionregistrationv1.ValidatingAdmissionPolicy{}
		if err := c.Get(ctx, client.ObjectKey{Name: placementPolicyName}, pol); err != nil {
			t.Fatal(err)
		}
		drifted := pol.DeepCopy()
		drifted.Spec.FailurePolicy = ptrTo(admissionregistrationv1.Ignore)
		if err := c.Patch(ctx, drifted, client.MergeFrom(pol), client.FieldOwner(placementPolicyFieldOwner)); err != nil {
			t.Fatalf("drift policy: %v", err)
		}
		if err := c.Delete(ctx, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: placementPolicyName}}); err != nil {
			t.Fatalf("delete binding: %v", err)
		}
		unrelated := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
			ObjectMeta: metav1.ObjectMeta{Name: placementPolicyName},
			Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
				PolicyName:        "unrelated",
				ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
			},
		}
		if err := c.Create(ctx, unrelated, client.FieldOwner("someone-else")); err != nil {
			t.Fatalf("create unrelated binding: %v", err)
		}
		if err := ensurePlacementPolicy(ctx, c); err == nil {
			t.Fatalf("ensurePlacementPolicy took over an unrelated binding without error")
		}
		got := &admissionregistrationv1.ValidatingAdmissionPolicy{}
		if err := c.Get(ctx, client.ObjectKey{Name: placementPolicyName}, got); err != nil {
			t.Fatal(err)
		}
		if got.Spec.FailurePolicy == nil || *got.Spec.FailurePolicy != admissionregistrationv1.Ignore {
			t.Errorf("policy repaired during a refused collision; failurePolicy = %v", got.Spec.FailurePolicy)
		}
	})

	t.Run("refuses a matching spec held by an unknown controller", func(t *testing.T) {
		resetPlacement(t)
		other := metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "other", UID: "other-uid", Controller: ptrTo(true)}
		if err := c.Create(ctx, desiredPlacementBinding(other), client.FieldOwner("someone-else")); err != nil {
			t.Fatalf("create binding with unknown controller: %v", err)
		}
		if err := ensurePlacementPolicy(ctx, c); err == nil {
			t.Errorf("ensurePlacementPolicy displaced an unknown controller without error")
		}
		got := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
		if err := c.Get(ctx, client.ObjectKey{Name: placementPolicyName}, got); err != nil {
			t.Fatal(err)
		}
		if len(got.OwnerReferences) != 1 || got.OwnerReferences[0].Kind != "ConfigMap" {
			t.Errorf("owner references after refusal = %+v; want only the unknown controller", got.OwnerReferences)
		}
	})
}

// TestConfigReconcileBindingCollisionOnFirstInstall checks that a binding collision
// on a fresh cluster stops the standard DaemonSet from being created.
func TestConfigReconcileBindingCollisionOnFirstInstall(t *testing.T) {
	c := envtestClient(t)
	ctx := context.Background()

	if err := client.IgnoreNotFound(c.Delete(ctx, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: placementPolicyName}})); err != nil {
		t.Fatalf("delete binding: %v", err)
	}
	if err := client.IgnoreNotFound(c.Delete(ctx, &admissionregistrationv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: placementPolicyName}})); err != nil {
		t.Fatalf("delete policy: %v", err)
	}
	if err := client.IgnoreNotFound(c.Delete(ctx, &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Name: internal.BpfmanDsName, Namespace: "bpfman-config-test"}})); err != nil {
		t.Fatalf("delete daemonset: %v", err)
	}

	config := &unstructured.Unstructured{}
	config.SetAPIVersion("bpfman.io/v1alpha1")
	config.SetKind("Config")
	config.SetName(internal.BpfmanConfigName)
	config.Object["spec"] = map[string]interface{}{
		"namespace":     "bpfman-config-test",
		"agent":         map[string]interface{}{"image": "example.invalid/agent:test", "healthProbePort": int64(8081)},
		"configuration": "bpfman-config-test",
		"daemon":        map[string]interface{}{"image": "example.invalid/daemon:test"},
	}
	if err := client.IgnoreNotFound(c.Delete(ctx, config)); err != nil {
		t.Fatalf("delete config: %v", err)
	}
	ensureNamespace(t, c, "bpfman-config-test")
	if err := c.Create(ctx, config); err != nil {
		t.Fatalf("create Config: %v", err)
	}

	unrelated := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: placementPolicyName},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        "unrelated",
			ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
		},
	}
	if err := c.Create(ctx, unrelated, client.FieldOwner("someone-else")); err != nil {
		t.Fatalf("create unrelated binding: %v", err)
	}

	r := &BpfmanConfigReconciler{
		ClusterApplicationReconciler: ClusterApplicationReconciler{
			ReconcilerCommon: ReconcilerCommon[v1alpha1.ClusterBpfApplicationState, v1alpha1.ClusterBpfApplicationStateList]{
				Client: c,
				Scheme: c.Scheme(),
				Logger: logr.Discard(),
			},
		},
		BpfmanStandardDS: resolveConfigPath(internal.BpfmanDaemonManifestPath),
		CsiDriverDS:      resolveConfigPath(internal.BpfmanCsiDriverPath),
		vapSupported:     true,
	}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: internal.BpfmanConfigName}}

	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("finalizer reconcile: %v", err)
	}
	_, recErr := r.Reconcile(ctx, req)
	if recErr == nil {
		t.Errorf("reconcile with a binding collision returned no error")
	}

	err := c.Get(ctx, client.ObjectKey{Namespace: "bpfman-config-test", Name: internal.BpfmanDsName}, &appsv1.DaemonSet{})
	if !apierrors.IsNotFound(err) {
		t.Errorf("standard DaemonSet created despite a binding collision; get err = %v", err)
	}
}

// ensureNamespace creates the namespace unless it already exists.
func ensureNamespace(t *testing.T, c client.Client, name string) {
	t.Helper()
	ns := &unstructured.Unstructured{}
	ns.SetAPIVersion("v1")
	ns.SetKind("Namespace")
	ns.SetName(name)
	if err := c.Create(context.Background(), ns); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create namespace %s: %v", name, err)
	}
}

func TestPlacementPolicyForeignConfigOwnerEnvtest(t *testing.T) {
	c := envtestClient(t)
	ctx := context.Background()

	foreign := metav1.OwnerReference{APIVersion: "bpfman.io/v1alpha1", Kind: "Config", Name: "other-config", UID: "other-config-uid"}
	if err := c.Create(ctx, desiredPlacementBinding(foreign), client.FieldOwner("someone-else")); err != nil {
		t.Fatalf("create binding owned by another Config: %v", err)
	}
	before := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
	if err := c.Get(ctx, client.ObjectKey{Name: placementPolicyName}, before); err != nil {
		t.Fatal(err)
	}

	if err := ensurePlacementPolicy(ctx, c); err == nil {
		t.Errorf("ensurePlacementPolicy treated another Config as the legacy owner without error")
	}
	after := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
	if err := c.Get(ctx, client.ObjectKey{Name: placementPolicyName}, after); err != nil {
		t.Fatal(err)
	}
	if after.ResourceVersion != before.ResourceVersion {
		t.Errorf("binding written during a refusal; resourceVersion %s -> %s", before.ResourceVersion, after.ResourceVersion)
	}
	if len(after.OwnerReferences) != 1 || after.OwnerReferences[0].Name != "other-config" {
		t.Errorf("owner references after refusal = %+v; want only other-config", after.OwnerReferences)
	}
}

// TestPlacementPolicyForeignSpecEnvtest creates a policy and binding with a
// different spec, using kubectl rather than the operator, and checks that the
// operator refuses to replace them and leaves them unchanged.
func TestPlacementPolicyForeignSpecEnvtest(t *testing.T) {
	c := envtestClient(t)
	ctx := context.Background()

	if err := client.IgnoreNotFound(c.Delete(ctx, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: placementPolicyName}})); err != nil {
		t.Fatal(err)
	}
	if err := client.IgnoreNotFound(c.Delete(ctx, &admissionregistrationv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: placementPolicyName}})); err != nil {
		t.Fatal(err)
	}

	foreignPolicy := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: placementPolicyName},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
			FailurePolicy: ptrTo(admissionregistrationv1.Fail),
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
					RuleWithOperations: admissionregistrationv1.RuleWithOperations{
						Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
						Rule:       admissionregistrationv1.Rule{APIGroups: []string{"bpfman.io"}, APIVersions: []string{"*"}, Resources: []string{"bpfapplications"}},
					},
				}},
			},
			Validations: []admissionregistrationv1.Validation{{
				Expression: "request.namespace in ['approved_namespace']",
				Message:    "BpfApplication instances must be in an approved namespace.",
			}},
		},
	}
	foreignBinding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: placementPolicyName},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        placementPolicyName,
			ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
		},
	}
	if err := c.Create(ctx, foreignPolicy, client.FieldOwner("kubectl-client-side-apply")); err != nil {
		t.Fatalf("create foreign policy: %v", err)
	}
	if err := c.Create(ctx, foreignBinding, client.FieldOwner("kubectl-client-side-apply")); err != nil {
		t.Fatalf("create foreign binding: %v", err)
	}

	if err := ensurePlacementPolicy(ctx, c); err == nil {
		t.Errorf("ensurePlacementPolicy replaced a policy with a different spec without error")
	}
	got := &admissionregistrationv1.ValidatingAdmissionPolicy{}
	if err := c.Get(ctx, client.ObjectKey{Name: placementPolicyName}, got); err != nil {
		t.Fatal(err)
	}
	if got.Spec.Validations[0].Expression != "request.namespace in ['approved_namespace']" {
		t.Errorf("policy expression changed to %q", got.Spec.Validations[0].Expression)
	}
	if len(got.OwnerReferences) != 0 {
		t.Errorf("policy gained owner references %+v", got.OwnerReferences)
	}
}

// racingClient reports the binding as absent to the planner, and lets a foreign
// writer create it before the Get returns, so the operator's write lands on an
// object its plan did not see.
type racingClient struct {
	client.Client
	race  func()
	raced bool
}

func (r *racingClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if !r.raced && key.Name == placementPolicyName && obj.GetObjectKind().GroupVersionKind().Kind == "ValidatingAdmissionPolicyBinding" {
		r.raced = true
		r.race()
		return apierrors.NewNotFound(schema.GroupResource{Group: "admissionregistration.k8s.io", Resource: "validatingadmissionpolicybindings"}, key.Name)
	}
	return r.Client.Get(ctx, key, obj, opts...)
}

// TestPlacementPolicyCreateRaceEnvtest checks that a binding created by another
// writer between the planner's Get and the operator's write is not overwritten.
func TestPlacementPolicyCreateRaceEnvtest(t *testing.T) {
	c := envtestClient(t)
	ctx := context.Background()
	if err := client.IgnoreNotFound(c.Delete(ctx, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: placementPolicyName}})); err != nil {
		t.Fatalf("delete binding: %v", err)
	}
	if err := client.IgnoreNotFound(c.Delete(ctx, &admissionregistrationv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: placementPolicyName}})); err != nil {
		t.Fatalf("delete policy: %v", err)
	}

	foreign := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: placementPolicyName},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        "unrelated",
			ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
		},
	}
	rc := &racingClient{Client: c, race: func() {
		if err := c.Create(ctx, foreign.DeepCopy(), client.FieldOwner("someone-else")); err != nil {
			t.Fatalf("create racing binding: %v", err)
		}
	}}

	if err := ensurePlacementPolicy(ctx, rc); err == nil {
		t.Fatal("ensurePlacementPolicy succeeded although another writer created the binding first")
	}
	got := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
	if err := c.Get(ctx, client.ObjectKey{Name: placementPolicyName}, got); err != nil {
		t.Fatal(err)
	}
	if got.Spec.PolicyName != "unrelated" {
		t.Errorf("racing writer's binding was overwritten: policyName = %q", got.Spec.PolicyName)
	}
}

// waitForPlacementPolicy polls a server-side dry-run create in namespace until
// the policy denies it. A dry run that is admitted persists nothing, so the probe
// is safe while the admission chain catches up with the policy just applied.
func waitForPlacementPolicy(t *testing.T, c client.Client, namespace string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err := wait.PollUntilContextCancel(ctx, 100*time.Millisecond, true, func(ctx context.Context) (bool, error) {
		err := c.Create(ctx, bpfApplicationManifest(namespace, "placement-probe"), client.DryRunAll)
		return err != nil && strings.Contains(err.Error(), "may only be created or changed"), nil
	})
	if err != nil {
		t.Fatalf("placement policy not enforced in namespace %q: %v", namespace, err)
	}
}
