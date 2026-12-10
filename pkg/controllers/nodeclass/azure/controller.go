package azurenodeclass

import (
	"context"
	"errors"
	"fmt"
	"slices"

	nodeclassac "github.com/openshift/karpenter-operator/api/applyconfiguration/karpenter/v1alpha1"
	openshiftkarpenterv1 "github.com/openshift/karpenter-operator/api/karpenter/v1"
	openshiftkarpenterv1alpha1 "github.com/openshift/karpenter-operator/api/karpenter/v1alpha1"
	nodeclassapply "github.com/openshift/karpenter-operator/pkg/controllers/nodeclass/apply"
	nodeclassstatus "github.com/openshift/karpenter-operator/pkg/controllers/nodeclass/status"
	"github.com/openshift/karpenter-operator/pkg/fieldmanager"
	"github.com/openshift/karpenter-operator/pkg/hypershift"

	hyperv1beta1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	"github.com/awslabs/operatorpkg/status"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	metaac "k8s.io/client-go/applyconfigurations/meta/v1"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	azurekarpenterv1beta1 "github.com/Azure/karpenter-provider-azure/pkg/apis/v1beta1"
)

const finalizer = "hypershift.openshift.io/azure-nodeclass-finalizer"

// NodeClassController reconciles each OpenShiftAzureNodeClass in the hosted cluster into an AKSNodeClass
// with the same name and copies the AKSNodeClass conditions back.
type NodeClassController struct {
	hostedCache  cache.Cache
	hostedClient client.Client
	namespace    string

	// managementClient reads the HostedControlPlane and the user data Secrets from the management cluster.
	managementClient client.Client
}

func NewNodeClassController(hostedCluster cluster.Cluster, namespace string) *NodeClassController {
	return &NodeClassController{
		hostedCache:  hostedCluster.GetCache(),
		hostedClient: hostedCluster.GetClient(),
		namespace:    namespace,
	}
}

func (c *NodeClassController) Name() string {
	return "azure-nodeclass"
}

func (c *NodeClassController) SetupWithManager(mgr ctrl.Manager) error {
	c.managementClient = mgr.GetClient()

	// An AKSNodeClass has the name of its OpenShiftAzureNodeClass, so both map to the same request.
	return ctrl.NewControllerManagedBy(mgr).
		Named(c.Name()).
		WatchesRawSource(source.Kind[client.Object](c.hostedCache, &openshiftkarpenterv1alpha1.OpenShiftAzureNodeClass{}, &handler.EnqueueRequestForObject{})).
		WatchesRawSource(source.Kind[client.Object](c.hostedCache, &azurekarpenterv1beta1.AKSNodeClass{}, &handler.EnqueueRequestForObject{})).
		Watches(&hyperv1beta1.HostedControlPlane{}, handler.EnqueueRequestsFromMapFunc(c.mapToNodeClasses), builder.WithPredicates(hcpPredicate())).
		Watches(&corev1.Secret{}, hypershift.EnqueueNodeClassForUserDataSecret(), builder.WithPredicates(hypershift.KarpenterSecretPredicate())).
		Complete(c)
}

// hcpPredicate accepts the HostedControlPlane events that can change the user data and image of the NodeClasses: its
// creation and changes of its control plane version, such as an upgrade that completes.
func hcpPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(event.CreateEvent) bool { return true },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldHCP, oldOK := e.ObjectOld.(*hyperv1beta1.HostedControlPlane)
			newHCP, newOK := e.ObjectNew.(*hyperv1beta1.HostedControlPlane)
			return oldOK && newOK && hypershift.ControlPlaneVersionChanged(oldHCP, newHCP)
		},
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// mapToNodeClasses enqueues every OpenShiftAzureNodeClass.
func (c *NodeClassController) mapToNodeClasses(ctx context.Context, _ client.Object) []reconcile.Request {
	nodeClasses := &openshiftkarpenterv1alpha1.OpenShiftAzureNodeClassList{}
	if err := c.hostedClient.List(ctx, nodeClasses); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "Listing OpenShiftAzureNodeClasses")
		return nil
	}
	requests := make([]reconcile.Request, 0, len(nodeClasses.Items))
	for _, nodeClass := range nodeClasses.Items {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKey{Name: nodeClass.Name}})
	}
	return requests
}

func (c *NodeClassController) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	nodeClass := &openshiftkarpenterv1alpha1.OpenShiftAzureNodeClass{}
	if err := c.hostedClient.Get(ctx, req.NamespacedName, nodeClass); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !nodeClass.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, c.reconcileDelete(ctx, nodeClass)
	}

	if !controllerutil.ContainsFinalizer(nodeClass, finalizer) {
		original := nodeClass.DeepCopy()
		controllerutil.AddFinalizer(nodeClass, finalizer)
		if err := c.hostedClient.Patch(ctx, nodeClass, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
			return ctrl.Result{}, fmt.Errorf("adding finalizer: %w", err)
		}
	}

	hcp, err := hypershift.GetHostedControlPlane(ctx, c.managementClient, c.namespace)
	if err != nil {
		if errors.Is(err, hypershift.ErrHostedControlPlaneNotFound) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	userDataSecret, err := hypershift.GetUserDataSecret(ctx, c.managementClient, c.namespace, nodeClass.Name)
	if err != nil {
		if errors.Is(err, hypershift.ErrUserDataSecretNotFound) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	aksNodeClass, err := c.reconcileAKSNodeClass(ctx, nodeClass, hcp, userDataSecret)
	if err != nil {
		return ctrl.Result{}, err
	}

	if err := c.reconcileStatus(ctx, nodeClass, aksNodeClass); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// reconcileAKSNodeClass applies the generated spec and returns the AKSNodeClass with its current status.
func (c *NodeClassController) reconcileAKSNodeClass(ctx context.Context, nodeClass *openshiftkarpenterv1alpha1.OpenShiftAzureNodeClass, hcp *hyperv1beta1.HostedControlPlane, userDataSecret *corev1.Secret) (*azurekarpenterv1beta1.AKSNodeClass, error) {
	aksNodeClass := &azurekarpenterv1beta1.AKSNodeClass{ObjectMeta: metav1.ObjectMeta{Name: nodeClass.Name}}
	if err := c.hostedClient.Get(ctx, client.ObjectKeyFromObject(aksNodeClass), aksNodeClass); client.IgnoreNotFound(err) != nil {
		return nil, fmt.Errorf("getting AKSNodeClass: %w", err)
	}
	desired := aksNodeClassSpec(nodeClass.Spec)
	if err := reconcileAKSNodeClassRelease(&desired, aksNodeClass.Spec, nodeClass, hcp, userDataSecret); err != nil {
		return nil, err
	}
	// Check the live owner before applying, but don't include anyone else's references in the payload.
	withOwner := aksNodeClass.DeepCopy()
	if err := controllerutil.SetControllerReference(nodeClass, withOwner, c.hostedClient.Scheme()); err != nil {
		return nil, fmt.Errorf("setting AKSNodeClass owner: %w", err)
	}
	owner := metav1.GetControllerOfNoCopy(withOwner)
	u, err := nodeclassapply.SpecObject(c.hostedClient, aksNodeClass, &desired)
	if err != nil {
		return nil, err
	}
	u.SetOwnerReferences([]metav1.OwnerReference{*owner})
	if err := c.hostedClient.Apply(ctx, client.ApplyConfigurationFromUnstructured(u), client.FieldOwner(fieldmanager.Default), client.ForceOwnership); err != nil {
		return nil, fmt.Errorf("applying AKSNodeClass: %w", err)
	}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, aksNodeClass); err != nil {
		return nil, fmt.Errorf("decoding applied AKSNodeClass: %w", err)
	}
	return aksNodeClass, nil
}

func (c *NodeClassController) reconcileStatus(ctx context.Context, nodeClass *openshiftkarpenterv1alpha1.OpenShiftAzureNodeClass, aksNodeClass *azurekarpenterv1beta1.AKSNodeClass) error {
	providerConditions := slices.DeleteFunc(slices.Clone(aksNodeClass.Status.Conditions), func(condition status.Condition) bool {
		return ignitionCondition(condition.Type)
	})
	conditions := nodeclassstatus.SyncConditions(nodeClass.Status.Conditions, providerConditions, nodeClass.Generation)
	desired := nodeclassac.OpenShiftAzureNodeClassStatus()
	for _, condition := range conditions {
		if condition.Type != openshiftkarpenterv1.ConditionTypeReady && !slices.ContainsFunc(providerConditions, func(provider status.Condition) bool {
			return provider.Type == condition.Type
		}) {
			continue
		}
		desired.WithConditions(metaac.Condition().WithType(condition.Type).WithStatus(condition.Status).
			WithReason(condition.Reason).WithMessage(condition.Message).
			WithObservedGeneration(condition.ObservedGeneration).WithLastTransitionTime(condition.LastTransitionTime))
	}
	config := nodeclassac.OpenShiftAzureNodeClass(nodeClass.Name).WithStatus(desired)
	if err := c.hostedClient.Status().Apply(ctx, config, client.FieldOwner(fieldmanager.Default), client.ForceOwnership); err != nil {
		return fmt.Errorf("applying OpenShiftAzureNodeClass status: %w", err)
	}
	return nil
}

func ignitionCondition(typ string) bool {
	return typ == openshiftkarpenterv1.ConditionTypeVersionResolved || typ == openshiftkarpenterv1.ConditionTypeSupportedVersionSkew
}

// reconcileDelete deletes the AKSNodeClass and removes the finalizer once the AKSNodeClass is gone.
// The garbage collector can't delete the AKSNodeClass, because the ValidatingAdmissionPolicy only
// allows the operator to delete it. The AKSNodeClass watch triggers a reconcile when it is gone.
func (c *NodeClassController) reconcileDelete(ctx context.Context, nodeClass *openshiftkarpenterv1alpha1.OpenShiftAzureNodeClass) error {
	aksNodeClass := &azurekarpenterv1beta1.AKSNodeClass{}
	aksNodeClass.Name = nodeClass.Name
	err := c.hostedClient.Delete(ctx, aksNodeClass)
	if err == nil {
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return fmt.Errorf("deleting AKSNodeClass: %w", err)
	}

	if controllerutil.ContainsFinalizer(nodeClass, finalizer) {
		original := nodeClass.DeepCopy()
		controllerutil.RemoveFinalizer(nodeClass, finalizer)
		if err := c.hostedClient.Patch(ctx, nodeClass, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
			return fmt.Errorf("removing finalizer: %w", err)
		}
	}
	return nil
}
