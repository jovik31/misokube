package servicepolicy

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"net/netip"
	"slices"

	"github/misokube/pkg/ebpf/loader"
	"github/misokube/pkg/tenantmeta"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// Host clients and external clients have no managed source veth. Keep their
// frontends separate so neither path can add a grant to a tenant Pod.
type hostFrontend struct {
	address  netip.AddrPort
	protocol corev1.Protocol
	external bool
}

type hostProxyPolicy map[hostFrontend][]Backend

func compileHostProxy(cidr netip.Prefix, input policyInputs) hostProxyPolicy {
	tenants, namespaces := indexOwnership(input.tenants, input.namespaces)
	byIP, byUID, byName := indexServices(input.services)
	pods, podIPs := indexPods(input.pods)
	endpoints := indexEndpointSlices(input.slices)
	workloads := indexVClusterWorkloads(input)
	addresses := indexAddressAllocations(input.addresses)
	nodePorts := make(map[int32]int)
	for _, service := range input.services {
		if service != nil {
			for _, port := range service.Spec.Ports {
				if (port.Protocol == "" || port.Protocol == corev1.ProtocolTCP) && port.NodePort != 0 {
					nodePorts[port.NodePort]++
				}
			}
		}
	}

	out := make(hostProxyPolicy)
	for key, svc := range byName {
		ns := namespaces[key.Namespace]
		if svc == nil || !liveNamespace(ns) {
			continue
		}
		owner, err := tenantmeta.BoundTenant(ns)
		vip, valid := serviceIPv4(svc)
		if err != nil || !valid || !cidr.Contains(vip) || byIP[vip] != svc || byUID[svc.UID] != svc ||
			svc.Spec.SessionAffinity == corev1.ServiceAffinityClientIP {
			continue
		}
		allocation := allocationIdentity{Tenant: owner, ServiceUID: svc.UID}
		if input.addresses != nil {
			address := addresses[vip.String()]
			if !matchesAllocation(address, svc) {
				continue
			}
			allocation.AddressUID = address.UID
		}

		var rows []Backend
		var external netip.AddrPort
		if owner == tenantmeta.DefaultTenant {
			if _, valid := ipv4ClusterIP(svc); !valid {
				continue
			}
			switch key {
			case types.NamespacedName{Namespace: apiNamespace, Name: apiService}:
				rows = apiBackends(svc, vip, cidr, endpoints[key], input.pods)
			case types.NamespacedName{Namespace: tenantmeta.CoreDNSNamespace, Name: tenantmeta.CoreDNSServiceName}:
				if svc.Spec.Selector[tenantmeta.CoreDNSPodLabel] != tenantmeta.CoreDNSServiceName || !hasDNSPorts(svc.Spec.Ports) ||
					len(dnsEndpointPods(svc, endpoints[key], pods, podIPs)) == 0 {
					continue
				}
				rows, _ = serviceBackends(svc, vip, endpoints[key], pods, podIPs)
				rows = slices.DeleteFunc(rows, func(b Backend) bool { return b.Port != dnsPort || b.TargetPort != dnsPort })
			default:
				rows = platformBackends(svc, vip, endpoints[key], pods)
			}
		} else {
			// A worker can expose the registered HTTPS NodePort even when no
			// tenant clients are local. Neither its kubelet port nor the VIP
			// is made available through this path.
			if svc.Spec.Type != corev1.ServiceTypeNodePort || svc.Spec.ExternalTrafficPolicy == corev1.ServiceExternalTrafficPolicyLocal ||
				tenantOf(ns, tenants) != owner || tenantmeta.RegisteredVCluster(ns) != svc.Name ||
				!input.nodeIP.Is4() || !input.nodeIP.IsGlobalUnicast() || cidr.Contains(input.nodeIP) {
				continue
			}
			if _, valid := vclusterAPIVIP(svc, owner); !valid || len(svc.Spec.Selector) != 2 || tenants[owner].UID == "" {
				continue
			}
			for _, port := range svc.Spec.Ports {
				if port.Protocol == corev1.ProtocolTCP && port.Name == "https" && port.Port == apiFrontendPort &&
					port.TargetPort == intstr.FromInt32(8443) && validPort(port.NodePort) && nodePorts[port.NodePort] == 1 {
					external = netip.AddrPortFrom(input.nodeIP, uint16(port.NodePort))
				}
			}
			if !external.IsValid() {
				continue
			}
			allocation.TenantUID = tenants[owner].UID
			rows, _ = serviceBackends(svc, vip, endpoints[key], pods, podIPs)
			rows, _ = workloads.verifyVClusterAPIBackends(rows, pods, owner)
			if slices.ContainsFunc(rows, func(b Backend) bool {
				return pods[b.PodUID].Spec.ServiceAccountName != "vc-"+owner
			}) {
				continue
			}
		}
		if slices.ContainsFunc(rows, func(row Backend) bool { return cidr.Contains(row.IP) }) {
			continue
		}
		for _, row := range rows {
			if !external.IsValid() && svc.Spec.InternalTrafficPolicy != nil && *svc.Spec.InternalTrafficPolicy == corev1.ServiceInternalTrafficPolicyLocal {
				pod := pods[row.PodUID]
				if row.IP != input.nodeIP && (pod == nil || input.nodeName == "" || pod.Spec.NodeName != input.nodeName) {
					continue
				}
			}
			row.allocation = allocation
			frontend := hostFrontend{address: netip.AddrPortFrom(vip, row.Port), protocol: row.Protocol}
			if external.IsValid() {
				frontend.address, frontend.external = external, true
			}
			out[frontend] = append(out[frontend], row)
		}
	}
	for frontend, rows := range out {
		slices.SortFunc(rows, func(a, b Backend) int {
			return cmp.Or(a.IP.Compare(b.IP), cmp.Compare(a.TargetPort, b.TargetPort))
		})
		out[frontend] = slices.Compact(rows)
	}
	return out
}

// Host-network Pods can share an IP with unrelated Pods. Verify a controller
// slice against the exact platform Pod UID, host IP, account and service port.
// This exception is deliberately absent from endpointPod and tenant grants.
func platformBackends(svc *corev1.Service, vip netip.Addr, endpoints []*discoveryv1.EndpointSlice, pods map[types.UID]*corev1.Pod) []Backend {
	var account, label, value string
	var port, target int32
	platform := svc.Namespace == "default" || svc.Namespace == "misokube-system"
	switch {
	case platform && svc.Name == "misokube-webhook":
		account, label, value, port, target = "orchestrator-service-account", "app", "orchestrator", 443, 8443
	case platform && svc.Name == "tenant-api":
		account, label, value, port, target = "tenant-api", "app", "tenant-api", 8080, 8080
	case svc.Namespace == "kube-system" && svc.Name == "metrics-server":
		account, label, value, port = "metrics-server", "k8s-app", "metrics-server", 443
	default:
		return nil
	}
	if len(svc.Spec.Ports) != 1 || svc.Spec.Selector[label] != value {
		return nil
	}
	p := svc.Spec.Ports[0]
	if p.Name != "https" || p.Port != port || p.Protocol != corev1.ProtocolTCP {
		return nil
	}
	var rows []Backend
	for _, slice := range endpoints {
		if !serviceOwnsSlice(svc, slice) || len(slice.Ports) != 1 {
			return nil
		}
		ep := slice.Ports[0]
		if ep.Name == nil || *ep.Name != p.Name || ep.Protocol == nil || *ep.Protocol != p.Protocol ||
			ep.Port == nil || !validPort(*ep.Port) || (target != 0 && *ep.Port != target) {
			return nil
		}
		for _, endpoint := range slice.Endpoints {
			if !readyEndpoint(endpoint) {
				continue
			}
			ref := endpoint.TargetRef
			if ref == nil || ref.Kind != "Pod" || ref.Namespace != svc.Namespace || len(endpoint.Addresses) != 1 {
				return nil
			}
			ip, valid := ipv4(endpoint.Addresses[0])
			pod := pods[ref.UID]
			if !valid || pod == nil || pod.Name != ref.Name || pod.Namespace != ref.Namespace || !pod.Spec.HostNetwork ||
				pod.Status.PodIP != ip.String() || pod.Status.HostIP != pod.Status.PodIP || pod.DeletionTimestamp != nil ||
				pod.Status.Phase != corev1.PodRunning || pod.Spec.ServiceAccountName != account ||
				resolveTargetPort(pod, p) != *ep.Port {
				return nil
			}
			for key, want := range svc.Spec.Selector {
				if got, ok := pod.Labels[key]; !ok || got != want {
					return nil
				}
			}
			rows = append(rows, Backend{VIP: vip, Protocol: p.Protocol, Port: uint16(p.Port),
				IP: ip, TargetPort: uint16(*ep.Port), PodUID: pod.UID})
		}
	}
	return rows
}

// Only DNS and registered vCluster listeners target managed Pods. The API
// and host-network platform listeners must never acquire a Pod binding.
func bindLocalHostBackends(host hostProxyPolicy, local []LocalPod) {
	var grants []TenantPolicy
	for frontend, rows := range host {
		if frontend.external || frontend.address.Port() == dnsPort {
			grants = append(grants, TenantPolicy{Backends: rows})
		}
	}
	bindLocalBackends(grants, local)
}

// A host listener or NodePort has its own generation history even when a
// managed Pod grant exists for the same Service.
func (g *Guard) addHostProxy(ctx context.Context, out *loader.ServiceSnapshot, host hostProxyPolicy) error {
	lifetimes := make(map[netip.AddrPort]serviceLifetime)
	for frontend, rows := range host {
		for _, b := range rows {
			lifetime, exists := lifetimes[frontend.address]
			if !exists {
				lifetime = serviceLifetime{allocation: b.allocation, backends: make(map[netip.Addr]types.UID)}
				lifetimes[frontend.address] = lifetime
			}
			if b.allocation.ServiceUID == "" || lifetime.allocation != b.allocation {
				return fmt.Errorf("invalid host Service allocation for %s", frontend.address)
			}
			if b.PodUID != "" {
				if uid, ok := lifetime.backends[b.IP]; ok && uid != b.PodUID {
					return fmt.Errorf("conflicting host Service backend for %s at %s", frontend.address, b.IP)
				}
				lifetime.backends[b.IP] = b.PodUID
			}
		}
	}
	generations, err := serviceGenerationsWithPrefix(ctx, g.generations, lifetimes, "host-service/")
	if err != nil {
		return fmt.Errorf("prepare host Service generations: %w", err)
	}

	keys := slices.SortedFunc(maps.Keys(host), func(a, b hostFrontend) int {
		return cmp.Or(a.address.Compare(b.address), cmp.Compare(a.protocol, b.protocol))
	})
	for _, frontend := range keys {
		generation, ok := generations[frontend.address]
		if !ok {
			continue
		}
		f := loader.ServiceFrontend{
			Path: loader.ServiceHost, VIP: frontend.address.Addr(), Port: frontend.address.Port(),
			Protocol: serviceProtocol(frontend.protocol), Generation: uint32(generation),
		}
		if frontend.external {
			if f.VIP != g.nodeIP || frontend.protocol != corev1.ProtocolTCP {
				return fmt.Errorf("invalid NodePort listener %s", frontend.address)
			}
			f.Path = loader.ServiceNodePort
		} else if !g.serviceCIDR.Contains(f.VIP) {
			return fmt.Errorf("invalid host Service listener %s", frontend.address)
		}
		for _, row := range host[frontend] {
			if err := addServiceTarget(&f, row, g.serviceCIDR); err != nil {
				return err
			}
		}
		out.Frontends = append(out.Frontends, f)
	}
	return nil
}
