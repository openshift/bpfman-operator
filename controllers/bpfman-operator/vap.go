package bpfmanoperator

import (
	"context"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const (
	placementPolicyName = "bpfapplication-placement"

	// managedByLabel marks a policy as owned by this operator. A policy of the
	// same name without it is taken over on reconcile.
	managedByLabel = "bpfman.io/managed-by"
	managedByValue = "bpfman-operator"

	// placementPolicyExpression matches config/vap/bpfapplication-placement.yaml.
	placementPolicyExpression = "has(namespaceObject.metadata.labels) && " +
		"'bpfman.io/allow-namespaced-apps' in namespaceObject.metadata.labels && " +
		"namespaceObject.metadata.labels['bpfman.io/allow-namespaced-apps'] == 'true'"
	placementPolicyMessage = "BpfApplication instances may only be created or changed in a namespace labelled bpfman.io/allow-namespaced-apps=true."
)

// placementPolicyAPIServed reports whether the cluster serves
// ValidatingAdmissionPolicy. It is served from OpenShift 4.17 (Kubernetes 1.30).
func placementPolicyAPIServed(mapper meta.RESTMapper) bool {
	_, err := mapper.RESTMapping(schema.GroupKind{
		Group: "admissionregistration.k8s.io",
		Kind:  "ValidatingAdmissionPolicy",
	}, "v1")
	return err == nil
}

// reconcilePlacementPolicy creates or updates the placement policy and its
// binding. An existing policy of the same name that this operator does not
// own is taken over.
func reconcilePlacementPolicy(ctx context.Context, c client.Client) error {
	policy := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: placementPolicyName},
	}
	if _, err := controllerutil.CreateOrUpdate(ctx, c, policy, func() error {
		setManagedBy(&policy.ObjectMeta)
		policy.Spec = admissionregistrationv1.ValidatingAdmissionPolicySpec{
			FailurePolicy: ptrTo(admissionregistrationv1.Fail),
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
					RuleWithOperations: admissionregistrationv1.RuleWithOperations{
						Operations: []admissionregistrationv1.OperationType{
							admissionregistrationv1.Create,
							admissionregistrationv1.Update,
						},
						Rule: admissionregistrationv1.Rule{
							APIGroups:   []string{"bpfman.io"},
							APIVersions: []string{"*"},
							Resources:   []string{"bpfapplications"},
						},
					},
				}},
			},
			MatchConditions: []admissionregistrationv1.MatchCondition{{
				Name:       "create-or-spec-change",
				Expression: "request.operation == 'CREATE' || object.spec != oldObject.spec",
			}},
			Validations: []admissionregistrationv1.Validation{{
				Expression: placementPolicyExpression,
				Message:    placementPolicyMessage,
			}},
		}
		return nil
	}); err != nil {
		return err
	}

	binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: placementPolicyName},
	}
	_, err := controllerutil.CreateOrUpdate(ctx, c, binding, func() error {
		setManagedBy(&binding.ObjectMeta)
		binding.Spec = admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        placementPolicyName,
			ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
		}
		return nil
	})
	return err
}

func setManagedBy(meta *metav1.ObjectMeta) {
	if meta.Labels == nil {
		meta.Labels = map[string]string{}
	}
	meta.Labels[managedByLabel] = managedByValue
}

func ptrTo[T any](v T) *T {
	return &v
}
