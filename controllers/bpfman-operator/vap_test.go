package bpfmanoperator

import (
	"context"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func newVAPTestClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	return fake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjects(objs...).
		Build()
}

func TestReconcilePlacementPolicyCreatesPolicyAndBinding(t *testing.T) {
	c := newVAPTestClient(t)

	if err := reconcilePlacementPolicy(context.Background(), c); err != nil {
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

	if err := reconcilePlacementPolicy(context.Background(), c); err != nil {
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

	if err := reconcilePlacementPolicy(context.Background(), c); err != nil {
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
	if placementPolicyAPIServed(absent) {
		t.Errorf("API reported as served when the mapper has no ValidatingAdmissionPolicy")
	}

	present := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Group: gk.Group, Version: "v1"}})
	present.Add(gk.WithVersion("v1"), meta.RESTScopeRoot)
	if !placementPolicyAPIServed(present) {
		t.Errorf("API reported as absent when the mapper serves ValidatingAdmissionPolicy")
	}
}

