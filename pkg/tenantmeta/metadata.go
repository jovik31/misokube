package tenantmeta

import (
	"fmt"
	"net"
	"net/netip"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	// DefaultTenant is the identity assigned to the explicit infrastructure
	// Namespace allowlist. Workload Pods may not select it through Pod metadata.
	DefaultTenant = "default"

	NamespaceTenantLabel  = "misokube.com/tenant"
	NamespaceManagedLabel = "misokube.com/managed"
	// PodTenantLabel and PodTenantAnnotation are legacy workload-supplied
	// identities. TenantForPod rejects them rather than trusting their values.
	PodTenantLabel         = NamespaceTenantLabel
	PodTenantAnnotation    = "misokube.com/tenant"
	LegacyTenantLabel      = "misokube.io/tenant"
	LegacyTenantAnnotation = "misokube.io/tenant"
	VClusterAnnotation     = "misokube.com/vcluster"
	AllowHostDNSAnnotation = "misokube.com/allow-host-dns"

	CoreDNSNamespace   = "kube-system"
	CoreDNSServiceName = "kube-dns"
	CoreDNSPodLabel    = "k8s-app"

	// NodeTenantLabelPrefix is the label-name prefix used for Node tenant
	// membership. The tenant name is appended to this prefix.
	NodeTenantLabelPrefix = "misokube.com/tenant."

	// NodeVTEPReadyLabel reports that the node-local daemon published valid VTEP
	// metadata for the Node.
	NodeVTEPReadyLabel = "misokube.com/vtep-ready"

	// NodePolicyReadyLabel is maintained by the elected orchestrator.
	NodePolicyReadyLabel = "misokube.com/policy-ready"
	// The controller reserves this key for a NoSchedule taint. Existing
	// Pods can be readmitted by kubelet while local policy is rebuilding.
	NodePolicyTaint = "misokube.com/policy-unavailable"

	// NodeVTEPIPAnnotation stores the node VTEP IP address.
	NodeVTEPIPAnnotation = "misokube.com/vtep-ip"

	// NodeVTEPMACAnnotation stores the node VTEP MAC address.
	NodeVTEPMACAnnotation = "misokube.com/vtep-mac"
)

// RegisteredVCluster resolves a release in an administrator-owned host Namespace.
func RegisteredVCluster(namespace *corev1.Namespace) string {
	tenant, err := BoundTenant(namespace)
	if err != nil || tenant == "" || tenant == DefaultTenant || namespace.Annotations[VClusterAnnotation] != tenant {
		return ""
	}
	return tenant
}

// VTEP contains node-to-node tunnel endpoint metadata published on a Node.
type VTEP struct {
	IP  netip.Addr
	MAC net.HardwareAddr
}

// BoundTenant reads the administrator-owned Namespace binding. Only an
// explicit infrastructure allowlist may use the default tenant without a
// binding; all other namespaces must be enrolled before they can host Pods.
func BoundTenant(namespace *corev1.Namespace) (string, error) {
	if namespace == nil || namespace.Name == "" {
		return "", fmt.Errorf("tenant metadata: Namespace is missing")
	}
	if infrastructureNamespace(namespace.Name) {
		if tenant := namespace.Labels[NamespaceTenantLabel]; tenant != "" && tenant != DefaultTenant {
			return "", fmt.Errorf("infrastructure Namespace %q cannot be bound to tenant %q", namespace.Name, tenant)
		}
		if namespace.Annotations[VClusterAnnotation] != "" {
			return "", fmt.Errorf("infrastructure Namespace %q cannot carry a vCluster tenant registration", namespace.Name)
		}
		return DefaultTenant, nil
	}
	if namespace.Labels[NamespaceManagedLabel] != "true" {
		return "", fmt.Errorf("namespace %q is not enrolled for MisoKube tenant networking", namespace.Name)
	}
	tenant, exists := namespace.Labels[NamespaceTenantLabel]
	if !exists || tenant == "" || tenant == DefaultTenant || tenant == "system" {
		return "", fmt.Errorf("namespace %q has no valid named tenant binding", namespace.Name)
	}
	if release, registered := namespace.Annotations[VClusterAnnotation]; registered && release != tenant {
		return "", fmt.Errorf("namespace %q has an inconsistent vCluster tenant binding", namespace.Name)
	}
	if _, err := NodeTenantLabel(tenant); err != nil {
		return "", fmt.Errorf("invalid tenant binding on Namespace %q: %w", namespace.Name, err)
	}
	return tenant, nil
}

func TenantForPod(pod *corev1.Pod, namespace *corev1.Namespace) (string, error) {
	if pod == nil || namespace == nil || pod.Namespace == "" || pod.Namespace != namespace.Name {
		return "", fmt.Errorf("tenant metadata: Pod and Namespace identity do not match")
	}
	if err := ValidatePodMetadata(pod); err != nil {
		return "", err
	}
	return BoundTenant(namespace)
}

// ValidatePodMetadata also applies to previously admitted Pods observed by
// the Service compiler. Neither clients nor backends may claim an identity.
func ValidatePodMetadata(pod *corev1.Pod) error {
	if pod == nil {
		return fmt.Errorf("tenant metadata: Pod is missing")
	}
	for _, key := range []string{PodTenantLabel, LegacyTenantLabel} {
		if _, exists := pod.Labels[key]; exists {
			return fmt.Errorf("pod-supplied tenant label %q is not trusted. Bind the host Namespace instead", key)
		}
	}
	for _, key := range []string{PodTenantAnnotation, LegacyTenantAnnotation} {
		if _, exists := pod.Annotations[key]; exists {
			return fmt.Errorf("pod-supplied tenant annotation %q is not trusted. Bind the host Namespace instead", key)
		}
	}
	return nil
}

func infrastructureNamespace(name string) bool {
	switch name {
	case "default", "kube-system", "kube-public", "kube-node-lease", "misokube-system":
		return true
	default:
		return false
	}
}

// NodeTenantLabel returns the Node label key used to represent membership of
// one tenant on a Node. A Tenant name is a DNS subdomain, and "tenant."
// leaves 56 characters in the label's 63-character name component.
func NodeTenantLabel(tenant string) (string, error) {
	if errs := validation.IsDNS1123Subdomain(tenant); len(errs) != 0 {
		return "", fmt.Errorf("tenant metadata: invalid tenant name %q: %s", tenant, strings.Join(errs, "; "))
	}

	key := NodeTenantLabelPrefix + tenant
	if errs := validation.IsQualifiedName(key); len(errs) != 0 {
		return "", fmt.Errorf("tenant metadata: invalid tenant name %q: %s", tenant, strings.Join(errs, "; "))
	}

	return key, nil
}

// HasTenant reports whether labels contain membership for tenant.
func HasTenant(labels map[string]string, tenant string) bool {
	key, err := NodeTenantLabel(tenant)
	if err != nil {
		return false
	}

	return labels[key] == "true"
}

// Tenants returns all MIsoKube tenant names represented by Node membership
// labels. The returned list is sorted.
func Tenants(labels map[string]string) []string {
	out := make([]string, 0)

	for key, value := range labels {
		if value != "true" || !strings.HasPrefix(key, NodeTenantLabelPrefix) {
			continue
		}

		tenant := strings.TrimPrefix(key, NodeTenantLabelPrefix)
		if tenant == "" {
			continue
		}

		out = append(out, tenant)
	}

	sort.Strings(out)
	return out
}

// TenantCount returns the number of MIsoKube tenant memberships on a Node.
func TenantCount(labels map[string]string) int {
	count := 0
	for key, value := range labels {
		if value == "true" && strings.HasPrefix(key, NodeTenantLabelPrefix) {
			count++
		}
	}
	return count
}

// VTEPFromMetadata reads VTEP metadata from Node labels and annotations.
// ready is false when the daemon has not published a ready VTEP yet.
func VTEPFromMetadata(labels, annotations map[string]string) (vtep VTEP, ready bool, err error) {
	if labels[NodeVTEPReadyLabel] != "true" {
		return VTEP{}, false, nil
	}

	ipText := annotations[NodeVTEPIPAnnotation]
	macText := annotations[NodeVTEPMACAnnotation]
	if ipText == "" || macText == "" {
		return VTEP{}, false, fmt.Errorf("tenant metadata: VTEP is ready but IP or MAC annotation is missing")
	}

	ip, err := netip.ParseAddr(ipText)
	if err != nil {
		return VTEP{}, false, fmt.Errorf("tenant metadata: parse VTEP IP %q: %w", ipText, err)
	}
	if ip.Zone() != "" {
		return VTEP{}, false, fmt.Errorf("tenant metadata: VTEP IP %q must not contain a zone", ipText)
	}

	mac, err := net.ParseMAC(macText)
	if err != nil {
		return VTEP{}, false, fmt.Errorf("tenant metadata: parse VTEP MAC %q: %w", macText, err)
	}

	return VTEP{IP: ip.Unmap(), MAC: mac}, true, nil
}

// VTEPNodeMetadata returns the Node label and annotations that a daemon should
// publish after it creates its local VTEP.
func VTEPNodeMetadata(vtep VTEP) (map[string]string, map[string]string, error) {
	if !vtep.IP.IsValid() || vtep.IP.Zone() != "" {
		return nil, nil, fmt.Errorf("tenant metadata: invalid VTEP IP")
	}
	if len(vtep.MAC) == 0 {
		return nil, nil, fmt.Errorf("tenant metadata: invalid VTEP MAC")
	}

	labels := map[string]string{
		NodeVTEPReadyLabel: "true",
	}
	annotations := map[string]string{
		NodeVTEPIPAnnotation:  vtep.IP.Unmap().String(),
		NodeVTEPMACAnnotation: vtep.MAC.String(),
	}

	return labels, annotations, nil
}
