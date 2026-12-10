//go:build envtest

package ssa

import (
	"context"
	"slices"
	"testing"

	. "github.com/onsi/gomega"

	nodeclassac "github.com/openshift/karpenter-operator/api/applyconfiguration/karpenter/v1alpha1"
	openshiftkarpenterv1 "github.com/openshift/karpenter-operator/api/karpenter/v1"
	openshiftkarpenterv1alpha1 "github.com/openshift/karpenter-operator/api/karpenter/v1alpha1"
	"github.com/openshift/karpenter-operator/pkg/assets"
	"github.com/openshift/karpenter-operator/pkg/cloudprovider/azure"
	"github.com/openshift/karpenter-operator/pkg/fieldmanager"
	testfake "github.com/openshift/karpenter-operator/test/pkg/fake"

	hyperv1beta1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	"github.com/awslabs/operatorpkg/status"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	metaac "k8s.io/client-go/applyconfigurations/meta/v1"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	azurekarpenterv1beta1 "github.com/Azure/karpenter-provider-azure/pkg/apis/v1beta1"
)

func TestAzureNodeClassSSA(t *testing.T) {
	g := NewWithT(t)
	crds := slices.Clone(assets.AzureHCPCRDs)
	for _, crd := range assets.AzureCRDs {
		if crd.Spec.Names.Kind == "AKSNodeClass" {
			crds = append(crds, crd)
		}
	}
	env := &envtest.Environment{CRDs: crds}
	config, err := env.Start()
	g.Expect(err).NotTo(HaveOccurred())
	t.Cleanup(func() { g.Expect(env.Stop()).To(Succeed()) })
	scheme := runtime.NewScheme()
	g.Expect(clientgoscheme.AddToScheme(scheme)).To(Succeed())
	g.Expect(hyperv1beta1.AddToScheme(scheme)).To(Succeed())
	g.Expect(openshiftkarpenterv1alpha1.AddToScheme(scheme)).To(Succeed())
	g.Expect(azurekarpenterv1beta1.SchemeBuilder.AddToScheme(scheme)).To(Succeed())
	hostedClient, err := client.NewWithWatch(config, client.Options{Scheme: scheme})
	g.Expect(err).NotTo(HaveOccurred())

	const namespace = "clusters-example"
	managementClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&hyperv1beta1.HostedControlPlane{ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: namespace}},
		userDataSecret(namespace, "fresh"), userDataSecret(namespace, "default"),
	).Build()
	mgr, err := ctrl.NewManager(config, ctrl.Options{
		Scheme: scheme,
		NewClient: func(*rest.Config, client.Options) (client.Client, error) {
			return managementClient, nil
		},
	})
	g.Expect(err).NotTo(HaveOccurred())

	// Reconcile directly without starting the manager. The hook can advance ignition
	// status just after the controller reads the NodeClass.
	var afterNodeClassRead func(*openshiftkarpenterv1alpha1.OpenShiftAzureNodeClass)
	hostedCluster := &testfake.Cluster{Ca: &testfake.Cache{}, Cl: interceptor.NewClient(hostedClient, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if nc, ok := obj.(*openshiftkarpenterv1alpha1.OpenShiftAzureNodeClass); ok && afterNodeClassRead != nil {
				afterNodeClassRead(nc)
			}
			return nil
		},
	})}
	controllers := (&azure.Provider{}).HCPNodeClassProvider().NewControllers(mgr, hostedCluster, namespace)
	g.Expect(controllers).To(HaveLen(2))
	g.Expect(controllers[0].SetupWithManager(mgr)).To(Succeed())
	controller := controllers[0].(reconcile.Reconciler)
	vapController := controllers[1].(reconcile.Reconciler)

	t.Run("When a NodeClass is new, it should create the AKSNodeClass with defaults and keep its resource version on repeat applies", func(t *testing.T) {
		g := NewWithT(t)
		nodeClass := &openshiftkarpenterv1alpha1.OpenShiftAzureNodeClass{
			ObjectMeta: metav1.ObjectMeta{Name: "fresh"},
			Spec:       openshiftkarpenterv1alpha1.OpenShiftAzureNodeClassSpec{OSDiskSizeGiB: 256},
		}
		g.Expect(hostedClient.Create(t.Context(), nodeClass)).To(Succeed())
		key := client.ObjectKeyFromObject(nodeClass)
		_, err := controller.Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
		g.Expect(err).NotTo(HaveOccurred())
		aks := &azurekarpenterv1beta1.AKSNodeClass{}
		g.Expect(hostedClient.Get(t.Context(), key, aks)).To(Succeed())
		g.Expect(aks.Spec.OSDiskSizeGB).To(Equal(new(int32(256))))
		g.Expect(metav1.GetControllerOf(aks).UID).To(Equal(nodeClass.UID))
		g.Expect(aks.Spec.ImageFamily).NotTo(BeNil())
		fields := appliedFields(aks, fieldmanager.Default, "")
		g.Expect(fields).To(ContainSubstring(`"f:osDiskSizeGB"`))
		g.Expect(fields).NotTo(ContainSubstring(`"f:imageFamily"`))
		g.Expect(hostedClient.Get(t.Context(), key, nodeClass)).To(Succeed())
		aksRV, nodeClassRV := aks.ResourceVersion, nodeClass.ResourceVersion
		_, err = controller.Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(hostedClient.Get(t.Context(), key, aks)).To(Succeed())
		g.Expect(hostedClient.Get(t.Context(), key, nodeClass)).To(Succeed())
		g.Expect(aks.ResourceVersion).To(Equal(aksRV))
		g.Expect(nodeClass.ResourceVersion).To(Equal(nodeClassRV))
	})

	t.Run("When ignition applies status after the operator reads it, it should preserve the newer ignition fields and conditions", func(t *testing.T) {
		g := NewWithT(t)
		ctx := t.Context()
		nodeClass := &openshiftkarpenterv1alpha1.OpenShiftAzureNodeClass{ObjectMeta: metav1.ObjectMeta{Name: "default"}}
		g.Expect(hostedClient.Create(ctx, nodeClass)).To(Succeed())
		key := client.ObjectKeyFromObject(nodeClass)
		_, err := controller.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		g.Expect(err).NotTo(HaveOccurred())

		const completedReleaseImage = "quay.io/openshift-release-dev/ocp-release:4.21.10-x86_64"
		const desiredReleaseImage = "quay.io/openshift-release-dev/ocp-release:4.22.1-x86_64"
		transitionTime := metav1.Now()
		ignitionManager := client.FieldOwner("hypershift-ignition")
		applyIgnition := func(version, image string, resolved metav1.ConditionStatus, reason, message string) {
			ignition := nodeclassac.OpenShiftAzureNodeClass(nodeClass.Name).WithStatus(nodeclassac.OpenShiftAzureNodeClassStatus().
				WithVersion(version).WithReleaseImage(image).
				WithConditions(metaac.Condition().WithType("VersionResolved").WithStatus(resolved).
					WithReason(reason).WithMessage(message).WithLastTransitionTime(transitionTime)))
			g.Expect(hostedClient.Status().Apply(ctx, ignition, ignitionManager)).To(Succeed())
		}
		applyIgnition("4.21.10", completedReleaseImage, metav1.ConditionTrue, "VersionResolved", "Version is available")
		aks := &azurekarpenterv1beta1.AKSNodeClass{}
		g.Expect(hostedClient.Get(ctx, key, aks)).To(Succeed())
		aks.Status.Conditions = []status.Condition{{
			Type: azurekarpenterv1beta1.ConditionTypeSubnetsReady, Status: metav1.ConditionTrue,
			Reason: "SubnetsReady", LastTransitionTime: transitionTime,
		}}
		g.Expect(hostedClient.Status().Update(ctx, aks)).To(Succeed())
		afterNodeClassRead = func(stale *openshiftkarpenterv1alpha1.OpenShiftAzureNodeClass) {
			g.Expect(stale.Status.Version).To(Equal("4.21.10"))
			applyIgnition("4.22.1", desiredReleaseImage, metav1.ConditionFalse, "ResolutionFailed", "Version not available")
		}
		t.Cleanup(func() { afterNodeClassRead = nil })
		_, err = controller.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(hostedClient.Get(ctx, key, nodeClass)).To(Succeed())
		g.Expect(nodeClass.Status.Version).To(Equal("4.22.1"))
		g.Expect(nodeClass.Status.ReleaseImage).To(Equal(desiredReleaseImage))
		g.Expect(meta.IsStatusConditionFalse(nodeClass.Status.Conditions, "Ready")).To(BeTrue())
		g.Expect(meta.IsStatusConditionFalse(nodeClass.Status.Conditions, "VersionResolved")).To(BeTrue())
		g.Expect(meta.IsStatusConditionTrue(nodeClass.Status.Conditions, "SubnetsReady")).To(BeTrue())
		operatorFields := appliedFields(nodeClass, fieldmanager.Default, "status")
		g.Expect(operatorFields).To(ContainSubstring("SubnetsReady"))
		g.Expect(operatorFields).NotTo(ContainSubstring("VersionResolved"))
		g.Expect(operatorFields).NotTo(ContainSubstring("releaseImage"))
		ignitionFields := appliedFields(nodeClass, string(ignitionManager), "status")
		g.Expect(ignitionFields).To(ContainSubstring("VersionResolved"))
		g.Expect(ignitionFields).NotTo(ContainSubstring("Ready"))
	})

	t.Run("When the Azure policy and binding are reconciled, it should create them and keep their resource versions on repeat applies", func(t *testing.T) {
		g := NewWithT(t)
		ctx := t.Context()
		policy := &admissionv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: "karpenter.aksnodeclass.hypershift.io"}}
		binding := &admissionv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: "karpenter-binding.aksnodeclass.hypershift.io"}}
		_, err := vapController.Reconcile(ctx, ctrl.Request{})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(hostedClient.Get(ctx, client.ObjectKeyFromObject(policy), policy)).To(Succeed())
		g.Expect(hostedClient.Get(ctx, client.ObjectKeyFromObject(binding), binding)).To(Succeed())
		g.Expect(policy.Spec.FailurePolicy).To(Equal(new(admissionv1.Fail)))
		g.Expect(policy.Spec.MatchConstraints.MatchPolicy).To(Equal(new(admissionv1.Equivalent)))
		g.Expect(binding.Spec.ValidationActions).To(Equal([]admissionv1.ValidationAction{admissionv1.Deny}))
		g.Expect(appliedFields(policy, fieldmanager.Default, "")).To(ContainSubstring("exclude-hcco-user"))
		g.Expect(appliedFields(binding, fieldmanager.Default, "")).To(ContainSubstring("validationActions"))
		policyRV, bindingRV := policy.ResourceVersion, binding.ResourceVersion
		_, err = vapController.Reconcile(ctx, ctrl.Request{})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(hostedClient.Get(ctx, client.ObjectKeyFromObject(policy), policy)).To(Succeed())
		g.Expect(hostedClient.Get(ctx, client.ObjectKeyFromObject(binding), binding)).To(Succeed())
		g.Expect(policy.ResourceVersion).To(Equal(policyRV))
		g.Expect(binding.ResourceVersion).To(Equal(bindingRV))
	})
}

func userDataSecret(namespace, nodeClass string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "user-data-" + nodeClass + "-karpenter-a1b2c3d4",
			Namespace: namespace,
			Labels:    map[string]string{openshiftkarpenterv1.ManagedByKarpenterLabel: "true"},
			Annotations: map[string]string{
				openshiftkarpenterv1.TokenSecretNodePoolAnnotation:    namespace + "/" + nodeClass + "-karpenter",
				"hypershift.openshift.io/azure-marketplace-publisher": "azureopenshift",
				"hypershift.openshift.io/azure-marketplace-offer":     "aro4",
				"hypershift.openshift.io/azure-marketplace-sku":       "aro_421",
				"hypershift.openshift.io/azure-marketplace-version":   "9.6.20251015",
			},
		},
		Data: map[string][]byte{"value": []byte(`{"ignition":{"version":"3.2.0"}}`)},
	}
}

func appliedFields(obj client.Object, manager, subresource string) string {
	for _, entry := range obj.GetManagedFields() {
		if entry.Manager == manager && entry.Subresource == subresource && entry.Operation == metav1.ManagedFieldsOperationApply {
			return entry.FieldsV1.GetRawString()
		}
	}
	return ""
}
