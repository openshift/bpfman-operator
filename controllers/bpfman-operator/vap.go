package bpfmanoperator

import (
	"context"

	"github.com/go-logr/logr"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/bpfman/bpfman-operator/apis/v1alpha1"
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
// Only a missing kind reports false; any other lookup error is returned.
func placementPolicyAPIServed(mapper meta.RESTMapper) (bool, error) {
	_, err := mapper.RESTMapping(schema.GroupKind{
		Group: "admissionregistration.k8s.io",
		Kind:  "ValidatingAdmissionPolicy",
	}, "v1")
	if meta.IsNoMatchError(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// reconcilePlacementPolicy creates or updates the placement policy and its
// binding, both controlled by owner. An existing object of the same name that
// this operator does not own is taken over, and the takeover is logged.
func reconcilePlacementPolicy(ctx context.Context, c client.Client, owner *v1alpha1.Config, logger logr.Logger) error {
	policy := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: placementPolicyName},
	}
	if _, err := controllerutil.CreateOrUpdate(ctx, c, policy, func() error {
		if err := claimObject(policy, "ValidatingAdmissionPolicy", owner, c.Scheme(), logger); err != nil {
			return err
		}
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
		if err := claimObject(binding, "ValidatingAdmissionPolicyBinding", owner, c.Scheme(), logger); err != nil {
			return err
		}
		binding.Spec = admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        placementPolicyName,
			ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
		}
		return nil
	})
	return err
}

// claimObject marks obj as managed by the operator and makes owner its
// controller. A pre-existing object without the managed-by label is logged as a
// takeover before it is labelled.
func claimObject(obj client.Object, kind string, owner *v1alpha1.Config, scheme *runtime.Scheme, logger logr.Logger) error {
	if obj.GetResourceVersion() != "" && obj.GetLabels()[managedByLabel] != managedByValue {
		logger.Info("taking over a pre-existing object not managed by the operator", "kind", kind, "name", obj.GetName())
	}
	labels := obj.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels[managedByLabel] = managedByValue
	obj.SetLabels(labels)
	return controllerutil.SetControllerReference(owner, obj, scheme)
}

func ptrTo[T any](v T) *T {
	return &v
}
