package servicepolicy

import (
	"net/netip"

	misokubev1 "github/misokube/pkg/api/misokube.com/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/types"
)

// allocationIdentity distinguishes lifetimes of the same numeric Service VIP.
// AddressUID is empty when the cluster uses the legacy Service IP allocator.
type allocationIdentity struct {
	ServiceUID types.UID
	AddressUID types.UID
	Tenant     string
	TenantUID  types.UID
}

func indexAddressAllocations(addresses []*networkingv1.IPAddress) map[string]*networkingv1.IPAddress {
	byName := make(map[string]*networkingv1.IPAddress, len(addresses))
	for _, address := range addresses {
		if address != nil {
			indexUnique(byName, address.Name, address)
		}
	}
	return byName
}

// bindAllocations attaches API identity after both ordinary and infrastructure
// grants have been compiled. A nil addresses map selects the legacy allocator.
func bindAllocations(policies []TenantPolicy, servicesByIP map[netip.Addr]*corev1.Service, tenantsByName map[string]*misokubev1.Tenant,
	addresses map[string]*networkingv1.IPAddress,
) []TenantPolicy {
	var bound []TenantPolicy
	for _, policy := range policies {
		identity := allocationIdentity{Tenant: policy.Tenant}
		if tenant := tenantsByName[policy.Tenant]; tenant != nil {
			identity.TenantUID = tenant.UID
		}
		current := TenantPolicy{Tenant: policy.Tenant, Sources: policy.Sources}
		for _, backend := range policy.Backends {
			service := servicesByIP[backend.VIP]
			if service == nil || service.UID == "" {
				continue
			}
			backend.allocation = identity
			backend.allocation.ServiceUID = service.UID
			if addresses != nil {
				address := addresses[backend.VIP.String()]
				if !matchesAllocation(address, service) {
					continue
				}
				backend.allocation.AddressUID = address.UID
			}
			current.Backends = append(current.Backends, backend)
		}
		if len(current.Backends) != 0 {
			bound = append(bound, current)
		}
	}
	return bound
}

func matchesAllocation(address *networkingv1.IPAddress, service *corev1.Service) bool {
	if address == nil || address.UID == "" || address.DeletionTimestamp != nil {
		return false
	}
	parent := address.Spec.ParentRef
	return parent != nil && parent.Group == "" && parent.Resource == "services" &&
		parent.Namespace == service.Namespace && parent.Name == service.Name
}

// bindLocalBackends binds local delivery to the CNI interface for the exact
// backend Pod. A Kubernetes endpoint can be ahead of or behind CNI state.
func bindLocalBackends(policies []TenantPolicy, localPods []LocalPod) {
	localByIP := make(map[netip.Addr]LocalPod, len(localPods))
	for _, local := range localPods {
		indexUnique(localByIP, local.IP, local)
	}
	for _, policy := range policies {
		for i := range policy.Backends {
			backend := &policy.Backends[i]
			backend.localIfIndex, backend.localIfName = 0, ""
			local := localByIP[backend.IP]
			if backend.PodUID != "" && local.UID == backend.PodUID && local.IfIndex > 0 && local.IfName != "" {
				backend.localIfIndex = local.IfIndex
				backend.localIfName = local.IfName
			}
		}
	}
}
