package azurenodeclass

import (
	"cmp"
	"fmt"
	"math"

	openshiftkarpenterv1 "github.com/openshift/karpenter-operator/api/karpenter/v1"
	openshiftkarpenterv1alpha1 "github.com/openshift/karpenter-operator/api/karpenter/v1alpha1"
	nodeclassapply "github.com/openshift/karpenter-operator/pkg/controllers/nodeclass/apply"
	"github.com/openshift/karpenter-operator/pkg/hypershift"

	hyperv1beta1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"sigs.k8s.io/controller-runtime/pkg/client"

	azurekarpenterv1beta1 "github.com/Azure/karpenter-provider-azure/pkg/apis/v1beta1"
	"github.com/samber/lo"
)

// defaultOSDiskSizeGiB matches the OS disk size of HyperShift NodePools created with the HCP CLI.
const defaultOSDiskSizeGiB int32 = 120

const (
	marketplacePublisherAnnotation = "hypershift.openshift.io/azure-marketplace-publisher"
	marketplaceOfferAnnotation     = "hypershift.openshift.io/azure-marketplace-offer"
	marketplaceSKUAnnotation       = "hypershift.openshift.io/azure-marketplace-sku"
	marketplaceVersionAnnotation   = "hypershift.openshift.io/azure-marketplace-version"
)

// aksNodeClassSpec returns the AKSNodeClass spec for an OpenShiftAzureNodeClass.
// The Marketplace image and user data are left unset; they come from the ignition pipeline.
func aksNodeClassSpec(spec openshiftkarpenterv1alpha1.OpenShiftAzureNodeClassSpec) (azurekarpenterv1beta1.AKSNodeClassSpec, error) {
	kubelet, err := aksKubeletConfiguration(spec.Kubelet)
	if err != nil {
		return azurekarpenterv1beta1.AKSNodeClassSpec{}, err
	}

	// Azure rejects securityProfile.encryptionAtHost on subscriptions without the EncryptionAtHost feature
	// registered, even when it is false, so the field is set only when host encryption is enabled and left
	// nil otherwise, matching the documented default of "Disabled".
	var security *azurekarpenterv1beta1.Security
	if spec.Security.Encryption.HostEncryption == openshiftkarpenterv1alpha1.AzureHostEncryptionEnabled {
		security = &azurekarpenterv1beta1.Security{EncryptionAtHost: new(true)}
	}

	// Omit CRD defaults from the SSA payload. Apply leaves omitted fields the
	// operator never owned unchanged, so it doesn't clear and re-default them on each reconcile.
	return azurekarpenterv1beta1.AKSNodeClassSpec{
		VNETSubnetID: lo.EmptyableToPtr(spec.VNETSubnetID),
		OSDiskSizeGB: new(cmp.Or(spec.OSDiskSizeGiB, defaultOSDiskSizeGiB)),
		Tags:         spec.Tags,
		MaxPods:      lo.EmptyableToPtr(spec.Kubelet.MaxPods),
		Kubelet:      kubelet,
		Security:     security,
	}, nil
}

func aksNodeClassApplyObject(cl client.Client, obj *azurekarpenterv1beta1.AKSNodeClass, spec *azurekarpenterv1beta1.AKSNodeClassSpec) (*unstructured.Unstructured, error) {
	u, err := nodeclassapply.SpecObject(cl, obj, spec)
	if err != nil {
		return nil, err
	}
	// The provider type serializes an unset quota period as "0s". In OpenShift
	// mode the running kubelet gets its config from Ignition, but the provider
	// still includes the quota period in the drift hash. Omit it so the operator
	// doesn't override the CRD default or take ownership of the field.
	unstructured.RemoveNestedField(u.Object, "spec", "kubelet", "cpuCFSQuotaPeriod")
	return u, nil
}

// aksKubeletConfiguration projects CPU and memory kubeReserved and the
// memory.available and nodefs.available hard eviction thresholds. The Azure
// provider uses these fields to estimate allocatable resources before launch.
// MaxPods maps separately to AKSNodeClass.spec.maxPods. HyperShift Ignition
// configures the kubelet from the wrapper NodeClass, so other settings don't
// need to be copied to the AKSNodeClass.
func aksKubeletConfiguration(kubelet openshiftkarpenterv1.KubeletConfiguration) (*azurekarpenterv1beta1.KubeletConfiguration, error) {
	reserved, err := aksKubeReserved(kubelet.KubeReserved)
	if err != nil {
		return nil, err
	}
	eviction := azurekarpenterv1beta1.EvictionThreshold{
		MemoryAvailable: lo.EmptyableToPtr(string(kubelet.EvictionHard["memory.available"])),
		NodeFsAvailable: lo.EmptyableToPtr(string(kubelet.EvictionHard["nodefs.available"])),
	}
	if reserved == nil && eviction.MemoryAvailable == nil && eviction.NodeFsAvailable == nil {
		return nil, nil
	}
	config := &azurekarpenterv1beta1.KubeletConfiguration{KubeReserved: reserved}
	if eviction.MemoryAvailable != nil || eviction.NodeFsAvailable != nil {
		config.EvictionHard = &eviction
	}
	return config, nil
}

func aksKubeReserved(kubeReserved map[string]string) (*azurekarpenterv1beta1.KubeReserved, error) {
	var reserved azurekarpenterv1beta1.KubeReserved
	if value, ok := kubeReserved["cpu"]; ok {
		quantity, err := resource.ParseQuantity(value)
		if err != nil {
			return nil, fmt.Errorf("parsing kubeReserved cpu: %w", err)
		}
		if quantity.Sign() < 0 || quantity.Cmp(*resource.NewMilliQuantity(math.MaxInt32, resource.DecimalSI)) > 0 {
			return nil, fmt.Errorf("kubeReserved cpu %q is outside the Azure millicore range", value)
		}
		reserved.CPUMillicores = new(int32(quantity.MilliValue())) //nolint:gosec // Quantity is bounded to [0, MaxInt32] millicores above.
	}
	if value, ok := kubeReserved["memory"]; ok {
		quantity, err := resource.ParseQuantity(value)
		if err != nil {
			return nil, fmt.Errorf("parsing kubeReserved memory: %w", err)
		}
		const bytesPerMiB = 1024 * 1024
		if quantity.Sign() < 0 || quantity.Cmp(*resource.NewQuantity(math.MaxInt32*bytesPerMiB, resource.BinarySI)) > 0 {
			return nil, fmt.Errorf("kubeReserved memory %q is outside the Azure MiB range", value)
		}
		// Round up to whole MiB so the reservation isn't reduced during conversion.
		reserved.MemoryMB = new(int32((quantity.Value() + bytesPerMiB - 1) / bytesPerMiB)) //nolint:gosec // Quantity is bounded to [0, MaxInt32] MiB above.
	}
	if reserved.CPUMillicores == nil && reserved.MemoryMB == nil {
		return nil, nil
	}
	return &reserved, nil
}

// reconcileAKSNodeClassRelease adds the images and user data from the user data Secret to the desired spec.
// Unpinned NodeClasses keep their current values while the control plane upgrades.
func reconcileAKSNodeClassRelease(desired *azurekarpenterv1beta1.AKSNodeClassSpec, current azurekarpenterv1beta1.AKSNodeClassSpec, nodeClass *openshiftkarpenterv1alpha1.OpenShiftAzureNodeClass, hcp *hyperv1beta1.HostedControlPlane, userDataSecret *corev1.Secret) error {
	// Unpinned NodeClasses keep their current userData and images while the control plane upgrades.
	// This also holds back rotated ignition tokens, which is fine: a token is valid for 11h and rotated
	// after half of that, so a replaced token stays valid for another 5.5h.
	if hypershift.WaitsForControlPlaneUpgrade(hcp, nodeClass.Spec.Version) && current.UserData != nil && len(current.MarketplaceImages) > 0 {
		desired.UserData = current.UserData
		desired.MarketplaceImages = current.MarketplaceImages
		return nil
	}

	marketplaceImages, err := marketplaceImagesFromUserDataSecret(userDataSecret)
	if err != nil {
		return err
	}
	desired.UserData = new(string(userDataSecret.Data["value"]))
	desired.MarketplaceImages = marketplaceImages
	return nil
}

// marketplaceImagesFromUserDataSecret returns the Azure Marketplace image URN from the annotations of the user data Secret.
// Only the unsuffixed amd64 keys are read; further image metadata changes are tracked in AUTOSCALE-1084.
func marketplaceImagesFromUserDataSecret(secret *corev1.Secret) ([]string, error) {
	for _, annotation := range []string{
		marketplacePublisherAnnotation,
		marketplaceOfferAnnotation,
		marketplaceSKUAnnotation,
		marketplaceVersionAnnotation,
	} {
		if secret.Annotations[annotation] == "" {
			return nil, fmt.Errorf("user data secret %s/%s has missing or empty annotation %q", secret.Namespace, secret.Name, annotation)
		}
	}

	// TODO(LucasAndFlores): This formatting should be removed after we merge AUTOSCALE-1084 in hypershift.
	return []string{fmt.Sprintf("%s:%s:%s:%s",
		secret.Annotations[marketplacePublisherAnnotation],
		secret.Annotations[marketplaceOfferAnnotation],
		secret.Annotations[marketplaceSKUAnnotation],
		secret.Annotations[marketplaceVersionAnnotation],
	)}, nil
}
