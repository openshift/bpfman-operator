package bpfmanoperator

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/go-logr/logr"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/bpfman/bpfman-operator/apis/v1alpha1"
	"github.com/bpfman/bpfman-operator/internal"
)

func newVAPTestClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(objs...).
		Build()
}

func testConfigOwner() *v1alpha1.Config {
	return &v1alpha1.Config{
		ObjectMeta: metav1.ObjectMeta{Name: internal.BpfmanConfigName, UID: "config-uid"},
	}
}

// discoveryFailingMapper reports a discovery error for every lookup, as a
// transient API server failure would.
type discoveryFailingMapper struct {
	meta.RESTMapper
}

func (discoveryFailingMapper) RESTMapping(schema.GroupKind, ...string) (*meta.RESTMapping, error) {
	return nil, errors.New("connection refused")
}

func TestReconcilePlacementPolicyCreatesPolicyAndBinding(t *testing.T) {
	c := newVAPTestClient(t)

	if err := reconcilePlacementPolicy(context.Background(), c, testConfigOwner(), logr.Discard()); err != nil {
		t.Fatalf("reconcilePlacementPolicy: %v", err)
	}

	policy := &admissionregistrationv1.ValidatingAdmissionPolicy{}
	if err := c.Get(context.Background(), client.ObjectKey{Name: placementPolicyName}, policy); err != nil {
		t.Fatalf("policy not created: %v", err)
	}
	if policy.Labels[managedByLabel] != managedByValue {
		t.Errorf("policy managed-by label = %q, want %q", policy.Labels[managedByLabel], managedByValue)
	}
	if len(policy.Spec.Validations) != 1 || policy.Spec.Validations[0].Expression != placementPolicyExpression {
		t.Errorf("policy validation expression does not match the shipped expression")
	}

	binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
	if err := c.Get(context.Background(), client.ObjectKey{Name: placementPolicyName}, binding); err != nil {
		t.Fatalf("binding not created: %v", err)
	}
	if binding.Spec.PolicyName != placementPolicyName {
		t.Errorf("binding policyName = %q, want %q", binding.Spec.PolicyName, placementPolicyName)
	}
}

func TestReconcilePlacementPolicySetsConfigAsController(t *testing.T) {
	c := newVAPTestClient(t)

	if err := reconcilePlacementPolicy(context.Background(), c, testConfigOwner(), logr.Discard()); err != nil {
		t.Fatalf("reconcilePlacementPolicy: %v", err)
	}

	policy := &admissionregistrationv1.ValidatingAdmissionPolicy{}
	if err := c.Get(context.Background(), client.ObjectKey{Name: placementPolicyName}, policy); err != nil {
		t.Fatalf("get policy: %v", err)
	}
	assertControlledByConfig(t, "policy", policy.OwnerReferences)

	binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
	if err := c.Get(context.Background(), client.ObjectKey{Name: placementPolicyName}, binding); err != nil {
		t.Fatalf("get binding: %v", err)
	}
	assertControlledByConfig(t, "binding", binding.OwnerReferences)
}

func assertControlledByConfig(t *testing.T, what string, refs []metav1.OwnerReference) {
	t.Helper()
	for _, ref := range refs {
		if ref.Kind == "Config" && ref.Name == internal.BpfmanConfigName && ref.UID == "config-uid" && ref.Controller != nil && *ref.Controller {
			return
		}
	}
	t.Errorf("%s has no controller owner reference to the Config; refs = %+v", what, refs)
}

func TestReconcilePlacementPolicyAdoptsUnownedPolicy(t *testing.T) {
	// A policy of the same name published by hand (for example from the KCS)
	// carries none of our labels and a different expression. The operator takes
	// ownership of it and replaces its spec.
	existing := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: placementPolicyName},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
			Validations: []admissionregistrationv1.Validation{{Expression: "request.namespace in ['approved_namespace']"}},
		},
	}
	c := newVAPTestClient(t, existing)

	if err := reconcilePlacementPolicy(context.Background(), c, testConfigOwner(), logr.Discard()); err != nil {
		t.Fatalf("reconcilePlacementPolicy: %v", err)
	}

	policy := &admissionregistrationv1.ValidatingAdmissionPolicy{}
	if err := c.Get(context.Background(), client.ObjectKey{Name: placementPolicyName}, policy); err != nil {
		t.Fatalf("get policy: %v", err)
	}
	if policy.Labels[managedByLabel] != managedByValue {
		t.Errorf("adopted policy managed-by label = %q, want %q", policy.Labels[managedByLabel], managedByValue)
	}
	if policy.Spec.Validations[0].Expression != placementPolicyExpression {
		t.Errorf("adopted policy kept the foreign expression")
	}
}

func TestReconcilePlacementPolicyUpdatesStaleOwnedPolicy(t *testing.T) {
	stale := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:   placementPolicyName,
			Labels: map[string]string{managedByLabel: managedByValue},
		},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
			Validations: []admissionregistrationv1.Validation{{Expression: "false"}},
		},
	}
	c := newVAPTestClient(t, stale)

	if err := reconcilePlacementPolicy(context.Background(), c, testConfigOwner(), logr.Discard()); err != nil {
		t.Fatalf("reconcilePlacementPolicy: %v", err)
	}

	policy := &admissionregistrationv1.ValidatingAdmissionPolicy{}
	if err := c.Get(context.Background(), client.ObjectKey{Name: placementPolicyName}, policy); err != nil {
		t.Fatalf("get policy: %v", err)
	}
	if policy.Spec.Validations[0].Expression != placementPolicyExpression {
		t.Errorf("owned policy was not updated to the shipped expression")
	}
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

func TestPlacementPolicyYAMLMatchesShipped(t *testing.T) {
	f, err := os.Open("../../config/vap/bpfapplication-placement.yaml")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	dec := k8syaml.NewYAMLOrJSONDecoder(f, 4096)
	var shippedPolicy admissionregistrationv1.ValidatingAdmissionPolicy
	if err := dec.Decode(&shippedPolicy); err != nil {
		t.Fatalf("decode policy: %v", err)
	}
	var shippedBinding admissionregistrationv1.ValidatingAdmissionPolicyBinding
	if err := dec.Decode(&shippedBinding); err != nil {
		t.Fatalf("decode binding: %v", err)
	}

	c := newVAPTestClient(t)
	if err := reconcilePlacementPolicy(context.Background(), c, testConfigOwner(), logr.Discard()); err != nil {
		t.Fatalf("reconcilePlacementPolicy: %v", err)
	}

	policy := &admissionregistrationv1.ValidatingAdmissionPolicy{}
	if err := c.Get(context.Background(), client.ObjectKey{Name: placementPolicyName}, policy); err != nil {
		t.Fatalf("get policy: %v", err)
	}
	if !equality.Semantic.DeepEqual(shippedPolicy.Spec, policy.Spec) {
		t.Errorf("config/vap policy spec differs from the operator's:\nyaml: %+v\ngo:   %+v", shippedPolicy.Spec, policy.Spec)
	}

	binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
	if err := c.Get(context.Background(), client.ObjectKey{Name: placementPolicyName}, binding); err != nil {
		t.Fatalf("get binding: %v", err)
	}
	if !equality.Semantic.DeepEqual(shippedBinding.Spec, binding.Spec) {
		t.Errorf("config/vap binding spec differs from the operator's:\nyaml: %+v\ngo:   %+v", shippedBinding.Spec, binding.Spec)
	}
}
