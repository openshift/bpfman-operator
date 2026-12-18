package bpfmanoperator

import (
	"context"
	"encoding/json"
	"fmt"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/bpfman/bpfman-operator/internal"
)

const (
	placementPolicyName = "bpfapplication-placement"

	// placementPolicyFieldOwner is the server-side apply field manager. Fields
	// set by this manager are the operator's; labels and annotations set by
	// other actors are left alone.
	placementPolicyFieldOwner = "bpfman-operator"

	bpfApplicationCRDName = "bpfapplications.bpfman.io"

	// allowNamespacedAppsLabel is the namespace label that permits BpfApplication
	// creation and spec changes in that namespace.
	allowNamespacedAppsLabel = "bpfman.io/allow-namespaced-apps"

	metadataOnlyUpdateVariable   = "metadataOnlyUpdate"
	metadataOnlyUpdateExpression = "request.operation == 'UPDATE' && " +
		"(has(object.spec) ? object.spec : {}) == (has(oldObject.spec) ? oldObject.spec : {}) && " +
		"(has(object.metadata.labels) ? object.metadata.labels : {}) == (has(oldObject.metadata.labels) ? oldObject.metadata.labels : {}) && " +
		"(has(object.metadata.annotations) ? object.metadata.annotations : {}) == (has(oldObject.metadata.annotations) ? oldObject.metadata.annotations : {})"

	// placementPolicyExpression matches config/vap/bpfapplication-placement.yaml.
	placementPolicyExpression = "variables.metadataOnlyUpdate || " +
		"(has(namespaceObject.metadata.labels) && " +
		"'bpfman.io/allow-namespaced-apps' in namespaceObject.metadata.labels && " +
		"namespaceObject.metadata.labels['bpfman.io/allow-namespaced-apps'] == 'true')"
	placementPolicyMessage = "BpfApplication instances may only be created or changed in a namespace labelled bpfman.io/allow-namespaced-apps=true."
)

// Writes are name-scoped: a JSON patch repairs an existing object and a
// server-side apply writes an absent one. Delete
// is granted so that an existing object can gain this operator's owner reference:
// with OwnerReferencesPermissionEnforcement, setting an owner reference on an
// update needs delete on the dependent.
//+kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=validatingadmissionpolicies;validatingadmissionpolicybindings,verbs=create;get;list;watch;patch;delete,resourceNames=bpfapplication-placement
//+kubebuilder:rbac:groups=apiextensions.k8s.io,resources=customresourcedefinitions,verbs=get;list;watch,resourceNames=bpfapplications.bpfman.io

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

// ensurePlacementPolicy applies the placement policy and its binding with
// server-side apply and force ownership. A same-named object published by
// another actor is adopted only when its spec matches. Both objects are
// classified before either is written, so a refusal for one leaves both
// unchanged. The objects are owned by the BpfApplication CRD without
// blockOwnerDeletion, so they are garbage collected with the CRD and setting the
// owner needs no extra RBAC.
func ensurePlacementPolicy(ctx context.Context, c client.Client) error {
	owner, err := bpfApplicationCRDRef(ctx, c)
	if err != nil {
		return fmt.Errorf("resolve owner CustomResourceDefinition %q: %w", bpfApplicationCRDName, err)
	}

	objs := []client.Object{
		desiredPlacementPolicy(owner),
		desiredPlacementBinding(owner),
	}
	repairs := make([]*placementRepair, len(objs))
	for i, obj := range objs {
		repairs[i], err = planPlacementRepair(ctx, c, obj, owner)
		if err != nil {
			return fmt.Errorf("repair %T %q: %w", obj, placementPolicyName, err)
		}
	}
	for i, obj := range objs {
		if repairs[i] == nil {
			// Absent at plan time. Apply without force ownership, so a writer
			// that created the object after the plan with conflicting fields
			// fails this apply instead of being overwritten. A plain create
			// would need cluster-wide create permission, which the RBAC grant
			// does not carry.
			if err := c.Patch(ctx, obj, client.Apply, client.FieldOwner(placementPolicyFieldOwner)); err != nil {
				return fmt.Errorf("apply %T %q: %w", obj, placementPolicyName, err)
			}
			continue
		}
		if err := repairs[i].apply(ctx, c); err != nil {
			return fmt.Errorf("repair %T %q: %w", obj, placementPolicyName, err)
		}
		if err := c.Patch(ctx, obj, client.Apply, client.FieldOwner(placementPolicyFieldOwner), client.ForceOwnership); err != nil {
			return fmt.Errorf("apply %T %q: %w", obj, placementPolicyName, err)
		}
	}
	return nil
}

// placementRepair is a planned change to a live policy or binding. The plan is
// made before any write, so a refusal for one object never follows a write to
// another.
type placementRepair struct {
	live     *unstructured.Unstructured
	adopting bool
	patch    []byte // nil when only adoption is needed
}

// planPlacementRepair returns the change needed to bring a live object in line
// with desired. It returns nil when the object is absent. It refuses an object
// with an owner other than the CRD or a legacy Config, and an object this
// operator did not apply whose spec differs.
func planPlacementRepair(ctx context.Context, c client.Client, desired client.Object, owner metav1.OwnerReference) (*placementRepair, error) {
	want, err := runtime.DefaultUnstructuredConverter.ToUnstructured(desired)
	if err != nil {
		return nil, err
	}
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(desired.GetObjectKind().GroupVersionKind())
	if err := c.Get(ctx, client.ObjectKey{Name: desired.GetName()}, live); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}

	for _, ref := range live.GetOwnerReferences() {
		if !isRecognisedOwner(ref, owner) {
			return nil, fmt.Errorf("refusing to take over %s %q: it is owned by %s %q, which this operator does not manage",
				live.GetKind(), live.GetName(), ref.Kind, ref.Name)
		}
	}
	managed := appliedByOperator(live)
	specMatches := equality.Semantic.DeepEqual(live.Object["spec"], want["spec"])
	if !managed && !specMatches {
		return nil, fmt.Errorf("refusing to take over %s %q: it was not applied by this operator and its spec differs; remove it or make its spec match",
			live.GetKind(), live.GetName())
	}

	repair := &placementRepair{live: live, adopting: !managed}
	var ops []map[string]any
	if !specMatches {
		ops = append(ops, map[string]any{"op": "replace", "path": "/spec", "value": want["spec"]})
	}
	if !ownersExactly(live, owner) {
		ops = append(ops, map[string]any{"op": "replace", "path": "/metadata/ownerReferences", "value": []metav1.OwnerReference{owner}})
	}
	if len(ops) > 0 {
		ops = append([]map[string]any{{"op": "test", "path": "/metadata/resourceVersion", "value": live.GetResourceVersion()}}, ops...)
		repair.patch, err = json.Marshal(ops)
		if err != nil {
			return nil, err
		}
	}
	return repair, nil
}

// apply logs an adoption and then writes the planned patch, guarded by the live
// resourceVersion.
func (p *placementRepair) apply(ctx context.Context, c client.Client) error {
	if p.adopting {
		log.FromContext(ctx).Info("adopting existing object with a matching spec",
			"kind", p.live.GetKind(), "name", p.live.GetName(), "priorOwners", ownerNames(p.live))
	}
	if p.patch == nil {
		return nil
	}
	return c.Patch(ctx, p.live, client.RawPatch(types.JSONPatchType, p.patch), client.FieldOwner(placementPolicyFieldOwner))
}

// isRecognisedOwner reports whether ref is the bpfapplications CRD, matched by
// group, kind and name, or the bpfman-config Config. A CRD reference with a
// different UID is recognised, and planPlacementRepair replaces it.
func isRecognisedOwner(ref metav1.OwnerReference, crd metav1.OwnerReference) bool {
	gk := schema.FromAPIVersionAndKind(ref.APIVersion, ref.Kind).GroupKind()
	if gk == (schema.GroupKind{Group: "apiextensions.k8s.io", Kind: "CustomResourceDefinition"}) && ref.Name == crd.Name {
		return true
	}
	return gk == schema.GroupKind{Group: "bpfman.io", Kind: "Config"} && ref.Name == internal.BpfmanConfigName
}

// ownersExactly reports whether the object's only owner reference is the CRD.
func ownersExactly(obj client.Object, owner metav1.OwnerReference) bool {
	refs := obj.GetOwnerReferences()
	return len(refs) == 1 && refs[0].Kind == owner.Kind && refs[0].Name == owner.Name && refs[0].UID == owner.UID
}

func appliedByOperator(obj client.Object) bool {
	for _, mf := range obj.GetManagedFields() {
		if mf.Manager == placementPolicyFieldOwner {
			return true
		}
	}
	return false
}

func ownerNames(obj client.Object) []string {
	var names []string
	for _, ref := range obj.GetOwnerReferences() {
		names = append(names, ref.Kind+"/"+ref.Name)
	}
	return names
}

func bpfApplicationCRDRef(ctx context.Context, c client.Client) (metav1.OwnerReference, error) {
	var crd apiextensionsv1.CustomResourceDefinition
	if err := c.Get(ctx, client.ObjectKey{Name: bpfApplicationCRDName}, &crd); err != nil {
		return metav1.OwnerReference{}, err
	}
	return metav1.OwnerReference{
		APIVersion: apiextensionsv1.SchemeGroupVersion.String(),
		Kind:       "CustomResourceDefinition",
		Name:       crd.Name,
		UID:        crd.UID,
	}, nil
}

func desiredPlacementPolicy(owner metav1.OwnerReference) *admissionregistrationv1.ValidatingAdmissionPolicy {
	return &admissionregistrationv1.ValidatingAdmissionPolicy{
		TypeMeta: metav1.TypeMeta{
			APIVersion: admissionregistrationv1.SchemeGroupVersion.String(),
			Kind:       "ValidatingAdmissionPolicy",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:            placementPolicyName,
			OwnerReferences: []metav1.OwnerReference{owner},
		},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
			FailurePolicy: ptrTo(admissionregistrationv1.Fail),
			// The server defaults are set explicitly so the desired spec equals the
			// stored spec and repairSpec can compare them directly.
			MatchConstraints: &admissionregistrationv1.MatchResources{
				MatchPolicy:       ptrTo(admissionregistrationv1.Equivalent),
				NamespaceSelector: &metav1.LabelSelector{},
				ObjectSelector:    &metav1.LabelSelector{},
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
							Scope:       ptrTo(admissionregistrationv1.AllScopes),
						},
					},
				}},
			},
			Variables: []admissionregistrationv1.Variable{{
				Name:       metadataOnlyUpdateVariable,
				Expression: metadataOnlyUpdateExpression,
			}},
			Validations: []admissionregistrationv1.Validation{{
				Expression: placementPolicyExpression,
				Message:    placementPolicyMessage,
			}},
		},
	}
}

func desiredPlacementBinding(owner metav1.OwnerReference) *admissionregistrationv1.ValidatingAdmissionPolicyBinding {
	return &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		TypeMeta: metav1.TypeMeta{
			APIVersion: admissionregistrationv1.SchemeGroupVersion.String(),
			Kind:       "ValidatingAdmissionPolicyBinding",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:            placementPolicyName,
			OwnerReferences: []metav1.OwnerReference{owner},
		},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        placementPolicyName,
			ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
		},
	}
}

// placementPolicyConfigRequest maps a change to the placement policy or its
// binding to a reconcile of the Config, which applies them.
func placementPolicyConfigRequest(_ context.Context, _ client.Object) []ctrl.Request {
	return []ctrl.Request{{NamespacedName: types.NamespacedName{Name: internal.BpfmanConfigName}}}
}

func ptrTo[T any](v T) *T {
	return &v
}

// PlacementPolicyCacheByObject scopes the informer cache for the placement
// policy objects to their names, so list and watch RBAC can be limited with
// resourceNames. The admission objects are scoped only when the API is served,
// because the cache resolves their scope when it starts.
func PlacementPolicyCacheByObject(cfg *rest.Config) (map[client.Object]cache.ByObject, error) {
	httpClient, err := rest.HTTPClientFor(cfg)
	if err != nil {
		return nil, err
	}
	mapper, err := apiutil.NewDynamicRESTMapper(cfg, httpClient)
	if err != nil {
		return nil, err
	}
	served, err := placementPolicyAPIServed(mapper)
	if err != nil {
		return nil, err
	}

	byObject := map[client.Object]cache.ByObject{
		&apiextensionsv1.CustomResourceDefinition{}: {
			Field: fields.OneTermEqualSelector("metadata.name", bpfApplicationCRDName),
		},
	}
	if served {
		nameSelector := fields.OneTermEqualSelector("metadata.name", placementPolicyName)
		byObject[&admissionregistrationv1.ValidatingAdmissionPolicy{}] = cache.ByObject{Field: nameSelector}
		byObject[&admissionregistrationv1.ValidatingAdmissionPolicyBinding{}] = cache.ByObject{Field: nameSelector}
	}
	return byObject, nil
}
