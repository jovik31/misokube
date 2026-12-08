package servicepolicy

import (
	"net/netip"

	"github/misokube/pkg/tenantmeta"
)

func directPodIdentities(input policyInputs) map[netip.Addr]string {
	tenants, namespaces := indexOwnership(input.tenants, input.namespaces)
	byUID, byIP := indexPods(input.pods)
	identities := make(map[netip.Addr]string, len(byIP))
	localTenants := make(map[string]bool)
	for ip, pod := range byIP {
		if !usablePod(pod) || pod.Spec.NodeName == "" || byUID[pod.UID] != pod {
			continue
		}
		namespace := namespaces[pod.Namespace]
		if !liveNamespace(namespace) {
			continue
		}
		tenant, err := tenantmeta.TenantForPod(pod, namespace)
		if err != nil {
			continue
		}
		if tenant != tenantmeta.DefaultTenant {
			if owner := tenants[tenant]; owner == nil || owner.DeletionTimestamp != nil {
				continue
			}
		}
		identities[ip] = tenant
		if pod.Spec.NodeName == input.nodeName {
			localTenants[tenant] = true
		}
	}
	for ip, tenant := range identities {
		if !localTenants[tenant] {
			delete(identities, ip)
		}
	}
	return identities
}
