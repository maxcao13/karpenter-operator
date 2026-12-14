//go:build envtest

package ssa

import (
	"slices"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	openshiftkarpenterv1 "github.com/openshift/karpenter-operator/api/karpenter/v1"
	openshiftkarpenterv1alpha1 "github.com/openshift/karpenter-operator/api/karpenter/v1alpha1"
	"github.com/openshift/karpenter-operator/pkg/assets"
	azurenodeclass "github.com/openshift/karpenter-operator/pkg/controllers/nodeclass/azure"
	"github.com/openshift/karpenter-operator/pkg/fieldmanager"
	testfake "github.com/openshift/karpenter-operator/test/pkg/fake"

	hyperv1beta1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	azurekarpenterv1beta1 "github.com/Azure/karpenter-provider-azure/pkg/apis/v1beta1"
)

func TestAKSNodeClassReconcile(t *testing.T) {
	g := NewWithT(t)
	config := startAKSNodeClassEnvtest(t)
	scheme := runtime.NewScheme()
	for _, register := range []func(*runtime.Scheme) error{
		clientgoscheme.AddToScheme,
		hyperv1beta1.AddToScheme,
		openshiftkarpenterv1alpha1.AddToScheme,
		azurekarpenterv1beta1.SchemeBuilder.AddToScheme,
	} {
		g.Expect(register(scheme)).To(Succeed())
	}
	hostedClient, err := client.New(config, client.Options{Scheme: scheme})
	g.Expect(err).NotTo(HaveOccurred())

	const namespace = "clusters-example"
	managementClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&hyperv1beta1.HostedControlPlane{ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: namespace}},
		userDataSecret(namespace, "fresh"), userDataSecret(namespace, "tuned"),
	).Build()
	mgr, err := ctrl.NewManager(config, ctrl.Options{
		Scheme: scheme,
		NewClient: func(*rest.Config, client.Options) (client.Client, error) {
			return managementClient, nil
		},
	})
	g.Expect(err).NotTo(HaveOccurred())

	// Reconcile directly without starting the manager.
	hostedCluster := &testfake.Cluster{Ca: &testfake.Cache{}, Cl: hostedClient}
	controller := azurenodeclass.NewNodeClassController(hostedCluster, namespace)
	g.Expect(controller.SetupWithManager(mgr)).To(Succeed())

	t.Run("When a NodeClass is new, it should create the AKSNodeClass with defaults and keep its resource version on repeat applies", func(t *testing.T) {
		g := NewWithT(t)
		ctx := t.Context()
		nodeClass := &openshiftkarpenterv1alpha1.OpenShiftAzureNodeClass{
			ObjectMeta: metav1.ObjectMeta{Name: "fresh"},
		}
		g.Expect(hostedClient.Create(ctx, nodeClass)).To(Succeed())
		key := client.ObjectKeyFromObject(nodeClass)

		// Create the AKSNodeClass without taking ownership of its CRD defaults.
		_, err := controller.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		g.Expect(err).NotTo(HaveOccurred())
		aks := &azurekarpenterv1beta1.AKSNodeClass{}
		g.Expect(hostedClient.Get(ctx, key, aks)).To(Succeed())
		g.Expect(aks.Spec.OSDiskSizeGB).To(Equal(new(int32(120))))
		g.Expect(aks.Spec.WorkloadRuntime).To(Equal(new(azurekarpenterv1beta1.WorkloadRuntimeOCIContainer)))
		fields := operatorAppliedFields(aks)
		g.Expect(fields).To(ContainSubstring(`"f:osDiskSizeGB"`))
		g.Expect(fields).NotTo(ContainSubstring(`"f:workloadRuntime"`))

		// Reconcile the same spec and check that the resource version stays the same.
		aksRV := aks.ResourceVersion
		_, err = controller.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(hostedClient.Get(ctx, key, aks)).To(Succeed())
		g.Expect(aks.ResourceVersion).To(Equal(aksRV))
	})

	t.Run("When kubelet overrides change, it should remove only the overrides dropped from the wrapper", func(t *testing.T) {
		g := NewWithT(t)
		ctx := t.Context()
		nodeClass := &openshiftkarpenterv1alpha1.OpenShiftAzureNodeClass{
			ObjectMeta: metav1.ObjectMeta{Name: "tuned"},
			Spec: openshiftkarpenterv1alpha1.OpenShiftAzureNodeClassSpec{
				Kubelet: openshiftkarpenterv1.KubeletConfiguration{
					KubeReserved: map[string]string{"cpu": "500m", "memory": "1Gi"},
					EvictionHard: map[string]openshiftkarpenterv1.EvictionThreshold{"memory.available": "200Mi", "nodefs.available": "10%"},
				},
			},
		}
		g.Expect(hostedClient.Create(ctx, nodeClass)).To(Succeed())
		key := client.ObjectKeyFromObject(nodeClass)

		// Apply the kubelet overrides without taking ownership of the quota period.
		_, err := controller.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		g.Expect(err).NotTo(HaveOccurred())
		aks := &azurekarpenterv1beta1.AKSNodeClass{}
		g.Expect(hostedClient.Get(ctx, key, aks)).To(Succeed())
		g.Expect(aks.Spec.Kubelet).NotTo(BeNil())
		g.Expect(aks.Spec.Kubelet.KubeReserved).To(Equal(&azurekarpenterv1beta1.KubeReserved{CPUMillicores: new(int32(500)), MemoryMB: new(int32(1024))}))
		g.Expect(aks.Spec.Kubelet.EvictionHard).To(Equal(&azurekarpenterv1beta1.EvictionThreshold{MemoryAvailable: new("200Mi"), NodeFsAvailable: new("10%")}))
		g.Expect(aks.Spec.Kubelet.CPUCFSQuotaPeriod.Duration).To(Equal(100 * time.Millisecond))
		g.Expect(operatorAppliedFields(aks)).NotTo(ContainSubstring(`"f:cpuCFSQuotaPeriod"`))

		// Remove two overrides and check that the other settings stay in place.
		g.Expect(hostedClient.Get(ctx, key, nodeClass)).To(Succeed())
		delete(nodeClass.Spec.Kubelet.KubeReserved, "memory")
		delete(nodeClass.Spec.Kubelet.EvictionHard, "nodefs.available")
		g.Expect(hostedClient.Update(ctx, nodeClass)).To(Succeed())
		_, err = controller.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(hostedClient.Get(ctx, key, aks)).To(Succeed())
		g.Expect(aks.Spec.Kubelet).NotTo(BeNil())
		g.Expect(aks.Spec.Kubelet.KubeReserved).To(Equal(&azurekarpenterv1beta1.KubeReserved{CPUMillicores: new(int32(500))}))
		g.Expect(aks.Spec.Kubelet.EvictionHard).To(Equal(&azurekarpenterv1beta1.EvictionThreshold{MemoryAvailable: new("200Mi")}))
		g.Expect(aks.Spec.Kubelet.CPUCFSQuotaPeriod.Duration).To(Equal(100 * time.Millisecond))
	})
}

func startAKSNodeClassEnvtest(t *testing.T) *rest.Config {
	t.Helper()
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
	return config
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

func operatorAppliedFields(obj client.Object) string {
	for _, entry := range obj.GetManagedFields() {
		if entry.Manager == fieldmanager.KarpenterOperator && entry.Subresource == "" && entry.Operation == metav1.ManagedFieldsOperationApply {
			return entry.FieldsV1.GetRawString()
		}
	}
	return ""
}
