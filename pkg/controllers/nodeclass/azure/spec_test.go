package azurenodeclass

import (
	"testing"

	. "github.com/onsi/gomega"

	openshiftkarpenterv1 "github.com/openshift/karpenter-operator/api/karpenter/v1"
	openshiftkarpenterv1alpha1 "github.com/openshift/karpenter-operator/api/karpenter/v1alpha1"

	hyperv1beta1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	"k8s.io/apimachinery/pkg/runtime"

	azurekarpenterv1beta1 "github.com/Azure/karpenter-provider-azure/pkg/apis/v1beta1"
)

func TestAKSNodeClassSpec(t *testing.T) {
	tests := map[string]struct {
		spec openshiftkarpenterv1alpha1.OpenShiftAzureNodeClassSpec
		want azurekarpenterv1beta1.AKSNodeClassSpec
	}{
		"When the spec is empty, it should use the default OS disk size": {
			spec: openshiftkarpenterv1alpha1.OpenShiftAzureNodeClassSpec{},
			want: azurekarpenterv1beta1.AKSNodeClassSpec{
				OSDiskSizeGB: new(int32(120)),
			},
		},
		"When all fields are set, it should map each of them to the AKSNodeClass": {
			spec: openshiftkarpenterv1alpha1.OpenShiftAzureNodeClassSpec{
				VNETSubnetID:  "/subscriptions/0a8b5c3e-6f1d-4b2a-9c7e-2d4f8a1b3c5e/resourceGroups/example-rg/providers/Microsoft.Network/virtualNetworks/example-vnet/subnets/example-subnet",
				OSDiskSizeGiB: 256,
				Tags:          map[string]string{"cost-center": "platform"},
				Kubelet:       openshiftkarpenterv1.KubeletConfiguration{MaxPods: 110},
				Security: openshiftkarpenterv1alpha1.AzureSecurity{
					Encryption: openshiftkarpenterv1alpha1.AzureEncryption{
						HostEncryption: openshiftkarpenterv1alpha1.AzureHostEncryptionEnabled,
					},
				},
				Version: "4.21.3",
			},
			want: azurekarpenterv1beta1.AKSNodeClassSpec{
				VNETSubnetID: new("/subscriptions/0a8b5c3e-6f1d-4b2a-9c7e-2d4f8a1b3c5e/resourceGroups/example-rg/providers/Microsoft.Network/virtualNetworks/example-vnet/subnets/example-subnet"),
				OSDiskSizeGB: new(int32(256)),
				Tags:         map[string]string{"cost-center": "platform"},
				MaxPods:      new(int32(110)),
				Security: &azurekarpenterv1beta1.Security{
					EncryptionAtHost: new(true),
				},
			},
		},
		"When encryption at host is disabled, it should leave the AKSNodeClass security unset": {
			spec: openshiftkarpenterv1alpha1.OpenShiftAzureNodeClassSpec{
				Security: openshiftkarpenterv1alpha1.AzureSecurity{
					Encryption: openshiftkarpenterv1alpha1.AzureEncryption{
						HostEncryption: openshiftkarpenterv1alpha1.AzureHostEncryptionDisabled,
					},
				},
			},
			want: azurekarpenterv1beta1.AKSNodeClassSpec{
				OSDiskSizeGB: new(int32(120)),
			},
		},
		"When only maxPods is configured, it should preserve maxPods without setting kubelet": {
			spec: openshiftkarpenterv1alpha1.OpenShiftAzureNodeClassSpec{
				Kubelet: openshiftkarpenterv1.KubeletConfiguration{MaxPods: 110},
			},
			want: azurekarpenterv1beta1.AKSNodeClassSpec{
				OSDiskSizeGB: new(int32(120)),
				MaxPods:      new(int32(110)),
			},
		},
		"When the kubelet is configured without maxPods, it should leave maxPods unset": {
			spec: openshiftkarpenterv1alpha1.OpenShiftAzureNodeClassSpec{
				Kubelet: openshiftkarpenterv1.KubeletConfiguration{PodsPerCore: 10},
			},
			want: azurekarpenterv1beta1.AKSNodeClassSpec{
				OSDiskSizeGB: new(int32(120)),
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			got, err := aksNodeClassSpec(tc.spec)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(got).To(Equal(tc.want))
		})
	}
}

func TestAKSKubeletConfigurationFromNodeClassSpec(t *testing.T) {
	tests := map[string]struct {
		kubelet   openshiftkarpenterv1.KubeletConfiguration
		want      *azurekarpenterv1beta1.KubeletConfiguration
		wantError string
	}{
		"When kubelet settings are unset, it should leave the provider kubelet configuration unset": {
			want: nil,
		},
		"When all supported settings are configured, it should project reservations and hard eviction thresholds": {
			kubelet: openshiftkarpenterv1.KubeletConfiguration{
				KubeReserved: map[string]string{"cpu": "500m", "memory": "1Gi"},
				EvictionHard: map[string]openshiftkarpenterv1.EvictionThreshold{"memory.available": "200Mi", "nodefs.available": "10%"},
			},
			want: &azurekarpenterv1beta1.KubeletConfiguration{
				KubeReserved: &azurekarpenterv1beta1.KubeReserved{CPUMillicores: new(int32(500)), MemoryMB: new(int32(1024))},
				EvictionHard: &azurekarpenterv1beta1.EvictionThreshold{MemoryAvailable: new("200Mi"), NodeFsAvailable: new("10%")},
			},
		},
		"When only CPU is reserved, it should convert cores to millicores and leave memory unset": {
			kubelet: openshiftkarpenterv1.KubeletConfiguration{KubeReserved: map[string]string{"cpu": "1.5"}},
			want: &azurekarpenterv1beta1.KubeletConfiguration{
				KubeReserved: &azurekarpenterv1beta1.KubeReserved{CPUMillicores: new(int32(1500))},
			},
		},
		"When only memory is reserved, it should convert GiB to MiB and leave CPU unset": {
			kubelet: openshiftkarpenterv1.KubeletConfiguration{KubeReserved: map[string]string{"memory": "1.5Gi"}},
			want: &azurekarpenterv1beta1.KubeletConfiguration{
				KubeReserved: &azurekarpenterv1beta1.KubeReserved{MemoryMB: new(int32(1536))},
			},
		},
		"When reservations use fractional target units, it should round up to millicores and MiB": {
			kubelet: openshiftkarpenterv1.KubeletConfiguration{KubeReserved: map[string]string{"cpu": "500.1m", "memory": "800M"}},
			want: &azurekarpenterv1beta1.KubeletConfiguration{
				KubeReserved: &azurekarpenterv1beta1.KubeReserved{CPUMillicores: new(int32(501)), MemoryMB: new(int32(763))},
			},
		},
		"When only memory eviction is configured, it should preserve its percentage and leave nodefs unset": {
			kubelet: openshiftkarpenterv1.KubeletConfiguration{EvictionHard: map[string]openshiftkarpenterv1.EvictionThreshold{"memory.available": "10%"}},
			want: &azurekarpenterv1beta1.KubeletConfiguration{
				EvictionHard: &azurekarpenterv1beta1.EvictionThreshold{MemoryAvailable: new("10%")},
			},
		},
		"When only nodefs eviction is configured, it should preserve its quantity and leave memory unset": {
			kubelet: openshiftkarpenterv1.KubeletConfiguration{EvictionHard: map[string]openshiftkarpenterv1.EvictionThreshold{"nodefs.available": "5Gi"}},
			want: &azurekarpenterv1beta1.KubeletConfiguration{
				EvictionHard: &azurekarpenterv1beta1.EvictionThreshold{NodeFsAvailable: new("5Gi")},
			},
		},
		"When only unsupported settings are configured, it should leave provider kubelet defaults unset": {
			kubelet: openshiftkarpenterv1.KubeletConfiguration{
				PodsPerCore:  10,
				KubeReserved: map[string]string{"ephemeral-storage": "1Gi"},
				EvictionHard: map[string]openshiftkarpenterv1.EvictionThreshold{"imagefs.available": "15%"},
			},
			want: nil,
		},
		"When typed and overflow fields are set, it should map only typed fields": {
			kubelet: openshiftkarpenterv1.KubeletConfiguration{
				KubeReserved: map[string]string{"cpu": "500m"},
				Overflow:     runtime.RawExtension{Raw: []byte(`{"podPidsLimit":4096,"kubeReserved":{"cpu":"900m"}}`)},
			},
			want: &azurekarpenterv1beta1.KubeletConfiguration{
				KubeReserved: &azurekarpenterv1beta1.KubeReserved{CPUMillicores: new(int32(500))},
			},
		},
		"When only overflow fields are set, it should return nil": {
			kubelet: openshiftkarpenterv1.KubeletConfiguration{
				Overflow: runtime.RawExtension{Raw: []byte(`{"podPidsLimit":4096}`)},
			},
			want: nil,
		},
		"When reservations reach the provider integer limit, it should preserve them without overflowing": {
			kubelet: openshiftkarpenterv1.KubeletConfiguration{KubeReserved: map[string]string{"cpu": "2147483647m", "memory": "2147483647Mi"}},
			want: &azurekarpenterv1beta1.KubeletConfiguration{
				KubeReserved: &azurekarpenterv1beta1.KubeReserved{CPUMillicores: new(int32(2147483647)), MemoryMB: new(int32(2147483647))},
			},
		},
		"When CPU is not a quantity, it should return an error": {
			kubelet:   openshiftkarpenterv1.KubeletConfiguration{KubeReserved: map[string]string{"cpu": "invalid"}},
			wantError: "parsing kubeReserved cpu",
		},
		"When memory is not a quantity, it should return an error": {
			kubelet:   openshiftkarpenterv1.KubeletConfiguration{KubeReserved: map[string]string{"memory": "invalid"}},
			wantError: "parsing kubeReserved memory",
		},
		"When CPU exceeds the provider integer range, it should return an error without overflowing": {
			kubelet:   openshiftkarpenterv1.KubeletConfiguration{KubeReserved: map[string]string{"cpu": "2147483648m"}},
			wantError: "outside the Azure millicore range",
		},
		"When memory exceeds the provider integer range, it should return an error without overflowing": {
			kubelet:   openshiftkarpenterv1.KubeletConfiguration{KubeReserved: map[string]string{"memory": "2147483648Mi"}},
			wantError: "outside the Azure MiB range",
		},
		"When CPU is negative, it should return an error": {
			kubelet:   openshiftkarpenterv1.KubeletConfiguration{KubeReserved: map[string]string{"cpu": "-500m"}},
			wantError: "outside the Azure millicore range",
		},
		"When memory is negative, it should return an error": {
			kubelet:   openshiftkarpenterv1.KubeletConfiguration{KubeReserved: map[string]string{"memory": "-1Gi"}},
			wantError: "outside the Azure MiB range",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			got, err := aksKubeletConfiguration(tc.kubelet)
			if tc.wantError != "" {
				g.Expect(err).To(MatchError(ContainSubstring(tc.wantError)))
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(got).To(Equal(tc.want))
		})
	}
}

func TestReconcileAKSNodeClassReleaseMarketplaceImages(t *testing.T) {
	tests := map[string]struct {
		onlyARM64  bool
		wantImages []string
		wantError  string
	}{
		"When amd64 and arm64 marketplace annotations exist, it should use only amd64": {
			wantImages: []string{"azureopenshift:aro4:aro_421:9.6.20251015"},
		},
		"When only arm64 marketplace annotations exist, it should reject the missing amd64 publisher": {
			onlyARM64: true,
			wantError: "hypershift.openshift.io/azure-marketplace-publisher",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			secret := newUserDataSecret(userData421, marketplaceImage421)
			secret.Annotations["hypershift.openshift.io/azure-marketplace-publisher-arm64"] = "azureopenshift"
			secret.Annotations["hypershift.openshift.io/azure-marketplace-offer-arm64"] = "aro4"
			secret.Annotations["hypershift.openshift.io/azure-marketplace-sku-arm64"] = "aro_421-arm"
			secret.Annotations["hypershift.openshift.io/azure-marketplace-version-arm64"] = "9.6.20251016"
			if tc.onlyARM64 {
				for _, annotation := range []string{
					marketplacePublisherAnnotation,
					marketplaceOfferAnnotation,
					marketplaceSKUAnnotation,
					marketplaceVersionAnnotation,
				} {
					delete(secret.Annotations, annotation)
				}
			}

			desired := azurekarpenterv1beta1.AKSNodeClassSpec{}
			err := reconcileAKSNodeClassRelease(&desired, azurekarpenterv1beta1.AKSNodeClassSpec{}, newNodeClass(), stableHCP(), secret)
			if tc.wantError != "" {
				g.Expect(err).To(MatchError(ContainSubstring(tc.wantError)))
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(desired.MarketplaceImages).To(Equal(tc.wantImages))
		})
	}
}

func TestReconcileAKSNodeClassReleaseInvalidMarketplaceAnnotations(t *testing.T) {
	tests := map[string]struct {
		annotation string
		missing    bool
		wantError  string
	}{
		"When the publisher annotation is missing, it should return an error identifying it": {
			annotation: "hypershift.openshift.io/azure-marketplace-publisher",
			missing:    true,
			wantError:  "hypershift.openshift.io/azure-marketplace-publisher",
		},
		"When the publisher annotation is empty, it should return an error identifying it": {
			annotation: "hypershift.openshift.io/azure-marketplace-publisher",
			wantError:  "hypershift.openshift.io/azure-marketplace-publisher",
		},
		"When the offer annotation is missing, it should return an error identifying it": {
			annotation: "hypershift.openshift.io/azure-marketplace-offer",
			missing:    true,
			wantError:  "hypershift.openshift.io/azure-marketplace-offer",
		},
		"When the offer annotation is empty, it should return an error identifying it": {
			annotation: "hypershift.openshift.io/azure-marketplace-offer",
			wantError:  "hypershift.openshift.io/azure-marketplace-offer",
		},
		"When the SKU annotation is missing, it should return an error identifying it": {
			annotation: "hypershift.openshift.io/azure-marketplace-sku",
			missing:    true,
			wantError:  "hypershift.openshift.io/azure-marketplace-sku",
		},
		"When the SKU annotation is empty, it should return an error identifying it": {
			annotation: "hypershift.openshift.io/azure-marketplace-sku",
			wantError:  "hypershift.openshift.io/azure-marketplace-sku",
		},
		"When the version annotation is missing, it should return an error identifying it": {
			annotation: "hypershift.openshift.io/azure-marketplace-version",
			missing:    true,
			wantError:  "hypershift.openshift.io/azure-marketplace-version",
		},
		"When the version annotation is empty, it should return an error identifying it": {
			annotation: "hypershift.openshift.io/azure-marketplace-version",
			wantError:  "hypershift.openshift.io/azure-marketplace-version",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			userDataSecret := newUserDataSecret(userData421, marketplaceImage421)
			if tc.missing {
				delete(userDataSecret.Annotations, tc.annotation)
			} else {
				userDataSecret.Annotations[tc.annotation] = ""
			}

			desired := azurekarpenterv1beta1.AKSNodeClassSpec{}
			err := reconcileAKSNodeClassRelease(&desired, azurekarpenterv1beta1.AKSNodeClassSpec{}, newNodeClass(), stableHCP(), userDataSecret)
			g.Expect(err).To(MatchError(ContainSubstring(tc.wantError)))
		})
	}
}

func TestReconcileAKSNodeClassReleaseUpgradePreservation(t *testing.T) {
	marketplaceImages421 := []string{"azureopenshift:aro4:aro_421:9.6.20251015"}
	tests := map[string]struct {
		current   azurekarpenterv1beta1.AKSNodeClassSpec
		hcp       *hyperv1beta1.HostedControlPlane
		version   string
		wantError bool
	}{
		"When an unpinned NodeClass is waiting for an upgrade, it should preserve its release without validating unused image annotations": {
			current:   newAKSNodeClass(userData421, marketplaceImages421).Spec,
			hcp:       upgradingHCP(),
			wantError: false,
		},
		"When the control plane upgrade has completed, it should reject missing image annotations": {
			current:   newAKSNodeClass(userData421, marketplaceImages421).Spec,
			hcp:       upgradedHCP(),
			wantError: true,
		},
		"When the AKSNodeClass is new during an upgrade, it should reject missing image annotations": {
			hcp:       upgradingHCP(),
			wantError: true,
		},
		"When the NodeClass has a pinned version during an upgrade, it should reject missing image annotations": {
			current:   newAKSNodeClass(userData421, marketplaceImages421).Spec,
			hcp:       upgradingHCP(),
			version:   "4.21.10",
			wantError: true,
		},
		"When the current user data is unset during an upgrade, it should reject missing image annotations": {
			current:   azurekarpenterv1beta1.AKSNodeClassSpec{MarketplaceImages: marketplaceImages421},
			hcp:       upgradingHCP(),
			wantError: true,
		},
		"When the current marketplace images are unset during an upgrade, it should reject missing image annotations": {
			current:   azurekarpenterv1beta1.AKSNodeClassSpec{UserData: new(userData421)},
			hcp:       upgradingHCP(),
			wantError: true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			userDataSecret := newUserDataSecret(userData422, marketplaceImage422)
			delete(userDataSecret.Annotations, "hypershift.openshift.io/azure-marketplace-sku")
			nodeClass := newNodeClass()
			nodeClass.Spec.Version = tc.version

			got, err := aksNodeClassSpec(nodeClass.Spec)
			g.Expect(err).NotTo(HaveOccurred())
			err = reconcileAKSNodeClassRelease(&got, tc.current, nodeClass, tc.hcp, userDataSecret)
			if tc.wantError {
				g.Expect(err).To(MatchError(ContainSubstring("hypershift.openshift.io/azure-marketplace-sku")))
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(got.UserData).To(Equal(new(userData421)))
			g.Expect(got.MarketplaceImages).To(Equal(marketplaceImages421))
			g.Expect(got.OSDiskSizeGB).To(Equal(new(int32(256))))
		})
	}
}
