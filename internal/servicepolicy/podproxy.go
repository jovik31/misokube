package servicepolicy

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"net/netip"
	"strconv"
	"strings"

	"github/misokube/pkg/ebpf/loader"
	"golang.org/x/sys/unix"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

type selectorPublisher func(loader.ServiceSnapshot, uint64) error

// NewBPFGuard configures native Service publication without opening nftables
// or modifying any maps or links. The caller installs the TC hooks separately.
func NewBPFGuard(cidr, podCIDR netip.Prefix, nodeIP, vtep netip.Addr, generations generationStorage) (*Guard, error) {
	if !cidr.IsValid() || !cidr.Addr().Is4() || cidr.Bits() == 0 {
		return nil, fmt.Errorf("service guard: invalid IPv4 Service CIDR")
	}
	if !nodeIP.Is4() || !nodeIP.IsGlobalUnicast() || cidr.Contains(nodeIP) ||
		!vtep.Is4() || !vtep.IsGlobalUnicast() || cidr.Contains(vtep) {
		return nil, fmt.Errorf("service guard: expected unicast IPv4 node and VTEP addresses outside the Service CIDR")
	}
	if generations == nil {
		return nil, fmt.Errorf("service guard: generation storage is required")
	}
	if podCIDR.IsValid() && (!podCIDR.Contains(vtep) || podCIDR.Contains(nodeIP) ||
		podCIDR.Overlaps(cidr) || podCIDR != podCIDR.Masked()) {
		return nil, fmt.Errorf("service guard: invalid cluster Pod CIDR %s", podCIDR)
	}
	return &Guard{
		serviceCIDR: cidr.Masked(), clusterPodCIDR: podCIDR, nodeIP: nodeIP, vtep: vtep, generations: generations,
		selectBackends: loader.ReplaceNativeServices, checkSelectors: loader.RenewNativeServices,
	}, nil
}

// Publish all grants together, including an empty snapshot when the worker
// is fenced. A source may belong to several independent grants.
func (g *Guard) replaceNative(ctx context.Context, policy Policy, generations map[netip.Addr]uint16, deadline uint64) error {
	snapshot := loader.ServiceSnapshot{
		CIDR: g.serviceCIDR, PodCIDR: g.clusterPodCIDR, NodeIP: g.nodeIP, VTEP: g.vtep, Nodes: policy.nodeIPs,
		Frontends: []loader.ServiceFrontend{},
	}
	addNativeSources(&snapshot, policy)
	if err := addPodProxy(&snapshot, policy.Services, generations); err != nil {
		return err
	}
	if err := g.addHostProxy(ctx, &snapshot, policy.host); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := g.selectBackends(snapshot, deadline); err != nil {
		return fmt.Errorf("publish native Service policy: %w", err)
	}
	return nil
}

// Egress exceptions must match an exact verified source. Tenant names on
// sources and observed VIPs are used only to attribute denied requests.
func addNativeSources(snapshot *loader.ServiceSnapshot, policy Policy) {
	snapshot.Sources = make([]loader.ServiceSource, len(policy.Sources))
	sources := make(map[Source]*loader.ServiceSource, len(policy.Sources))
	for i, source := range policy.Sources {
		snapshot.Sources[i] = loader.ServiceSource{IP: source.IP, IfIndex: uint32(source.IfIndex)}
		// Invalidate old translations even if both IP and ifindex are
		// recycled. The full tenant name is checked separately by TC.
		if uid := policy.sourceUIDs[source]; uid != "" {
			snapshot.Sources[i].Generation = uint32(affinityID(string(uid)))
		}
		sources[source] = &snapshot.Sources[i]
	}
	for _, source := range policy.LegacyEgress {
		if row := sources[source]; row != nil {
			row.Legacy = true
		}
	}
	for _, client := range policy.HostAPI {
		if row := sources[client.Source]; row != nil {
			row.API = client.Destination
		}
	}
	for tenant, clients := range policy.observed.sources {
		for _, source := range clients {
			if row := sources[source]; row != nil {
				row.Tenant = tenant
			}
		}
	}
	owners := make(map[netip.Addr]string)
	for tenant, vips := range policy.observed.owned {
		for _, vip := range vips {
			owners[vip] = tenant
		}
	}
	for _, vip := range policy.observed.vips {
		snapshot.VIPs = append(snapshot.VIPs, loader.ServiceVIP{IP: vip, Tenant: owners[vip]})
	}
}

// Only tenant ClusterIPs use the TC affinity cache. Infrastructure and
// NodePort grants remain unavailable when they require affinity.
func proxyAffinitySeconds(spec *corev1.ServiceSpec, b Backend) (uint32, bool) {
	switch spec.SessionAffinity {
	case "", corev1.ServiceAffinityNone:
		return 0, true
	case corev1.ServiceAffinityClientIP:
		if (spec.Type != "" && spec.Type != corev1.ServiceTypeClusterIP) ||
			b.allocation.TenantUID == "" || b.PodUID == "" {
			return 0, false
		}
		seconds := corev1.DefaultClientIPServiceAffinitySeconds
		if config := spec.SessionAffinityConfig; config != nil && config.ClientIP != nil && config.ClientIP.TimeoutSeconds != nil {
			seconds = *config.ClientIP.TimeoutSeconds
		}
		if seconds > 0 && seconds <= 86400 {
			return uint32(seconds), true
		}
	}
	return 0, false
}

// Require an exact local CNI binding for Local traffic even on affinity hits.
func restrictProxyBackends(policies []TenantPolicy, services map[netip.Addr]*corev1.Service, decisions map[types.NamespacedName]serviceDecision) {
	unavailable := make(map[netip.Addr]string)
	ready := make(map[netip.Addr]bool)
	for i := range policies {
		eligible := policies[i].Backends[:0]
		for _, b := range policies[i].Backends {
			spec := &services[b.VIP].Spec
			seconds, supported := proxyAffinitySeconds(spec, b)
			switch {
			case !supported:
				unavailable[b.VIP] = "unsupported_session_affinity"
			case spec.InternalTrafficPolicy != nil && *spec.InternalTrafficPolicy == corev1.ServiceInternalTrafficPolicyLocal && b.localIfIndex == 0:
				unavailable[b.VIP] = "no_local_backends"
			default:
				ready[b.VIP] = true
				b.affinitySeconds = seconds
				eligible = append(eligible, b)
			}
		}
		policies[i].Backends = eligible
	}
	for vip, reason := range unavailable {
		svc := services[vip]
		key := types.NamespacedName{Namespace: svc.Namespace, Name: svc.Name}
		if d, ok := decisions[key]; !ready[vip] && ok && d.reason == "" {
			d.reason = reason
			decisions[key] = d
		}
	}
}

// Snapshot-local grant IDs and backend positions can change on each update.
// Cache only a stable hint. TC still verifies the caller and resolves a hit
// against the current frontend's eligible backends before selecting a slot.
func affinityID(fields ...string) uint64 {
	digest := sha256.Sum256([]byte(strings.Join(fields, "\x00")))
	return binary.BigEndian.Uint64(digest[:8])
}

func serviceProtocol(protocol corev1.Protocol) uint8 {
	switch protocol {
	case corev1.ProtocolTCP:
		return unix.IPPROTO_TCP
	case corev1.ProtocolUDP:
		return unix.IPPROTO_UDP
	default:
		return 0
	}
}

func addServiceTarget(frontend *loader.ServiceFrontend, backend Backend, cidr netip.Prefix) error {
	if !backend.IP.Is4() || !backend.IP.IsGlobalUnicast() || cidr.Contains(backend.IP) || backend.TargetPort == 0 ||
		backend.localIfIndex < 0 || frontend.Count == loader.ServiceSlotMax {
		return fmt.Errorf("invalid or oversized Service backend group for %s:%d", frontend.VIP, frontend.Port)
	}
	index := uint32(backend.localIfIndex)
	// Host-network listeners can also have a Pod UID. Only the DNS host
	// frontend uses a managed Pod. NodePorts always target managed Pods.
	if index == 0 && backend.PodUID != "" && (frontend.Path != loader.ServiceHost || frontend.Port == dnsPort) {
		index = loader.RemotePodIfIndex
	}
	frontend.Targets = append(frontend.Targets, loader.ServiceTarget{IP: backend.IP, Port: backend.TargetPort, IfIndex: index})
	frontend.Count++
	return nil
}

// Give each grant its own ephemeral group, including shared DNS and the
// restricted CoreDNS-to-API path. Separate frontend and membership keys
// avoid multiplying the number of sources by the number of Services.
func addPodProxy(out *loader.ServiceSnapshot, policies []TenantPolicy, generations map[netip.Addr]uint16) error {
	type tuple struct {
		addr     netip.AddrPort
		protocol uint8
	}
	index := make(map[tuple]int)
	for i, policy := range policies {
		if len(policy.Sources) == 0 || len(policy.Backends) == 0 {
			continue
		}
		group := uint32(i + 1)
		for _, source := range policy.Sources {
			out.Members = append(out.Members, loader.ServiceMember{IP: source.IP, IfIndex: uint32(source.IfIndex), Group: group})
		}
		for _, b := range policy.Backends {
			proto := serviceProtocol(b.Protocol)
			if !out.CIDR.Contains(b.VIP) || b.Port == 0 || proto == 0 || generations[b.VIP] == 0 {
				return fmt.Errorf("invalid Service translation for %s:%d", b.VIP, b.Port)
			}
			key := tuple{netip.AddrPortFrom(b.VIP, b.Port), proto}
			pos, found := index[key]
			if !found {
				pos = len(out.Frontends)
				index[key] = pos
				frontend := loader.ServiceFrontend{
					Path: loader.ServicePod, VIP: b.VIP, Port: b.Port, Protocol: proto, Group: group,
					Generation: uint32(generations[b.VIP]), AffinityTimeoutSeconds: b.affinitySeconds,
					Infrastructure: b.infrastructure,
				}
				if b.affinitySeconds != 0 {
					id := b.allocation
					frontend.AffinityID = affinityID(id.Tenant, string(id.TenantUID), string(id.ServiceUID), string(id.AddressUID))
				}
				out.Frontends = append(out.Frontends, frontend)
			}
			f := &out.Frontends[pos]
			if f.Group != group || f.AffinityTimeoutSeconds != b.affinitySeconds || f.Infrastructure != b.infrastructure {
				return fmt.Errorf("ambiguous Service backend group for %s/%s", key.addr, b.Protocol)
			}
			if err := addServiceTarget(f, b, out.CIDR); err != nil {
				return err
			}
			if b.affinitySeconds != 0 {
				f.BackendIDs = append(f.BackendIDs, affinityID(string(b.PodUID), b.IP.String(), strconv.Itoa(int(b.TargetPort))))
			}
		}
	}
	return nil
}
