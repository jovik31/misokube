package servicepolicy

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github/misokube/pkg/tenantmeta"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/knftables"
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

const (
	// Host DNS replies are recognized at VXLAN ingress via this ct mark.
	hostProxyMark uint32 = 1 << 15
	nodePortMark  uint32 = 1 << 31
	proxyMarkMask        = nodePortMark | hostProxyMark | serviceGenerationMask
	hostLease            = "fresh_host_proxy"
	hostGrants           = "host_proxy_grants"
	hostDNAT             = "host_dnat"
	nodePortDNAT         = "nodeport_dnat"
	hostVerify           = "verify_host_proxy"
)

func renewHostProxy(tx *knftables.Transaction) {
	tx.Flush(&knftables.Set{Name: hostLease})
	for _, protocol := range []string{"tcp", "udp"} {
		tx.Add(&knftables.Element{Set: hostLease, Key: []string{protocol}})
	}
}

// Host NAT runs only on a connection's first packet. Check both directions
// after DNAT on every packet so an old conntrack entry cannot survive policy
// withdrawal, lease expiry or a new allocation of the same NodePort.
func (g *Guard) addHostProxy(ctx context.Context, tx *knftables.Transaction, host hostProxyPolicy) error {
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

	tx.Add(&knftables.Set{Name: hostLease, Type: "inet_proto", Timeout: knftables.PtrTo(policyLease)})
	renewHostProxy(tx)
	// nft 1.1.x can abort when listing a six-field concatenated set.
	// Dispatch each five-field tuple to its exact allocation mark check.
	tx.Add(&knftables.Map{Name: hostGrants, Type: "ipv4_addr . inet_proto . inet_service . ipv4_addr . inet_service : verdict"})
	tx.Add(&knftables.Chain{Name: hostVerify})
	tx.Add(&knftables.Rule{Chain: hostVerify, Rule: fmt.Sprintf(
		"meta l4proto @%s ct original ip daddr . meta l4proto . ct original proto-dst . ct reply ip saddr . ct reply proto-src vmap @%s",
		hostLease, hostGrants)})
	tx.Add(&knftables.Rule{Chain: hostVerify, Rule: "counter drop"})

	const hostOutput, hostIngress, hostSNAT = "host_output", "host_ingress", "host_snat"
	for _, chain := range []struct {
		name     string
		kind     knftables.BaseChainType
		hook     knftables.BaseChainHook
		priority knftables.BaseChainPriority
	}{
		{hostDNAT, knftables.NATType, knftables.OutputHook, "-100"},
		{nodePortDNAT, knftables.NATType, knftables.PreroutingHook, "-100"},
		{hostSNAT, knftables.NATType, knftables.PostroutingHook, "99"},
		{hostOutput, knftables.FilterType, knftables.OutputHook, "-95"},
		{hostIngress, knftables.FilterType, knftables.PreroutingHook, "-95"},
	} {
		tx.Add(&knftables.Chain{Name: chain.name, Type: &chain.kind, Hook: &chain.hook, Priority: &chain.priority})
	}
	for _, origin := range []string{fmt.Sprintf("meta iifgroup %d", g.podInterfaceGroup), fmt.Sprintf("iifname %q", g.vxlanInterface)} {
		tx.Add(&knftables.Rule{Chain: nodePortDNAT, Rule: origin + " return"})
		tx.Add(&knftables.Rule{Chain: hostIngress, Rule: fmt.Sprintf(
			"ct direction original ct status dnat ct mark & %#x != 0 %s counter drop", hostProxyMark|nodePortMark, origin)})
	}
	for _, chain := range []string{hostOutput, hostIngress} {
		tx.Add(&knftables.Rule{Chain: chain, Rule: fmt.Sprintf(
			"ct status dnat ct mark & %#x != 0 jump %s", hostProxyMark|nodePortMark, hostVerify)})
	}
	tx.Add(&knftables.Rule{Chain: hostOutput, Rule: fmt.Sprintf("ct direction original ip daddr %s counter drop", g.serviceCIDR)})
	tx.Add(&knftables.Rule{Chain: hostSNAT, Rule: fmt.Sprintf(
		"ct direction original ct status dnat ct mark & %#x != 0 masquerade", nodePortMark)})
	tx.Add(&knftables.Rule{Chain: hostSNAT, Rule: fmt.Sprintf(
		"ct direction original ct status dnat ct mark & %#x != 0 oifname %q masquerade", hostProxyMark, g.vxlanInterface)})

	for _, chain := range []string{hostDNAT, nodePortDNAT} {
		tx.Add(&knftables.Map{Name: chain + "_targets", Type: "ipv4_addr . inet_proto . inet_service : verdict"})
		tx.Add(&knftables.Rule{Chain: chain, Rule: fmt.Sprintf(
			"meta l4proto @%s ct mark & %#x == 0 ip daddr . meta l4proto . th dport vmap @%s_targets",
			hostLease, proxyMarkMask, chain)})
	}
	keys := slices.SortedFunc(maps.Keys(host), func(a, b hostFrontend) int {
		return cmp.Or(a.address.Compare(b.address), cmp.Compare(a.protocol, b.protocol))
	})
	markChecks := make(map[uint32]string)
	for i, frontend := range keys {
		generation, ok := generations[frontend.address]
		if !ok {
			continue
		}
		dnat, mark := hostDNAT, hostProxyMark
		if frontend.external {
			dnat, mark = nodePortDNAT, nodePortMark
		}
		mark |= uint32(generation) << generationShift
		if _, exists := markChecks[mark]; !exists {
			check := fmt.Sprintf("host_mark_%x", mark)
			markChecks[mark] = check
			tx.Add(&knftables.Chain{Name: check})
			tx.Add(&knftables.Rule{Chain: check, Rule: fmt.Sprintf("ct mark & %#x == %#x counter return", proxyMarkMask, mark)})
			tx.Add(&knftables.Rule{Chain: check, Rule: "counter drop"})
		}
		chain := fmt.Sprintf("host_target_%d", i)
		tx.Add(&knftables.Chain{Name: chain})
		key := []string{frontend.address.Addr().String(), strings.ToLower(string(frontend.protocol)), strconv.Itoa(int(frontend.address.Port()))}
		tx.Add(&knftables.Element{Map: dnat + "_targets", Key: key, Value: []string{"goto " + chain}})
		tx.Add(&knftables.Rule{Chain: chain, Rule: fmt.Sprintf("ct mark set ct mark | %#x", mark)})
		rows := host[frontend]
		for j, row := range rows {
			tx.Add(&knftables.Element{Map: hostGrants, Key: append(key, row.IP.String(), strconv.Itoa(int(row.TargetPort))),
				Value: []string{"goto " + markChecks[mark]}})
			choose := ""
			if remaining := len(rows) - j; remaining > 1 {
				choose = fmt.Sprintf("numgen random mod %d == 0 ", remaining)
			}
			tx.Add(&knftables.Rule{Chain: chain, Rule: fmt.Sprintf("meta l4proto %s %sdnat to %s:%d", key[1], choose, row.IP, row.TargetPort)})
		}
	}
	return nil
}

// A Pod reaching a different node's HTTPS NodePort over the underlay would
// otherwise look like an external client after outbound masquerading.
func blockPodNodePorts(tx *knftables.Transaction, nodes []netip.Addr, host hostProxyPolicy) {
	var ports []uint16
	for frontend := range host {
		if frontend.external {
			ports = append(ports, frontend.address.Port())
		}
	}
	if len(ports) == 0 {
		return
	}
	tx.Add(&knftables.Set{Name: "proxy_nodes", Type: "ipv4_addr"})
	for _, ip := range nodes {
		tx.Add(&knftables.Element{Set: "proxy_nodes", Key: []string{ip.String()}})
	}
	tx.Add(&knftables.Set{Name: "external_ports", Type: "inet_service"})
	slices.Sort(ports)
	for _, port := range ports {
		tx.Add(&knftables.Element{Set: "external_ports", Key: []string{strconv.Itoa(int(port))}})
	}
	tx.Add(&knftables.Rule{Chain: guardAuthorize, Rule: "ct direction original ip daddr @proxy_nodes tcp dport @external_ports counter drop"})
}
