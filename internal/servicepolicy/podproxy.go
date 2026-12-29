package servicepolicy

import (
	"fmt"
	"net/netip"
	"slices"
	"strconv"

	"github/misokube/pkg/ebpf/loader"
	"golang.org/x/sys/unix"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/knftables"
)

// The TC selector writes a one-based slot into the packet mark. This field
// is independent of the persistent allocation generation in the ct mark.
const (
	slotShift           = 16
	slotMask     uint32 = loader.ServiceSlotMax << slotShift
	serviceSlots        = "service_slots"
	podDNAT             = "pod_dnat"
	podHairpin          = "pod_hairpin"
)

type selectorPublisher func([]loader.ServiceFrontend, []loader.ServiceMember) error

type serviceSelectors struct {
	frontends []loader.ServiceFrontend
	members   []loader.ServiceMember
}

// EnableServiceProxy must be called before the first deny-only installation
// and before constructing the watcher.
func (g *Guard) EnableServiceProxy() {
	g.selectBackends = loader.ReplaceServiceSelectors
	g.checkSelectors = loader.CheckServiceSelectors
}

// kube-proxy normally enforces locality and session affinity during
// selection. Require an exact local CNI binding for Local traffic and
// withhold Services whose requested affinity we cannot honor.
func restrictProxyBackends(policies []TenantPolicy, services map[netip.Addr]*corev1.Service, decisions map[types.NamespacedName]serviceDecision) {
	unavailable := make(map[netip.Addr]string)
	ready := make(map[netip.Addr]bool)
	for i := range policies {
		policies[i].Backends = slices.DeleteFunc(policies[i].Backends, func(b Backend) bool {
			spec := services[b.VIP].Spec
			switch {
			case spec.SessionAffinity == corev1.ServiceAffinityClientIP:
				unavailable[b.VIP] = "unsupported_session_affinity"
			case spec.InternalTrafficPolicy != nil && *spec.InternalTrafficPolicy == corev1.ServiceInternalTrafficPolicyLocal && b.localIfIndex == 0:
				unavailable[b.VIP] = "no_local_backends"
			default:
				ready[b.VIP] = true
				return false
			}
			return true
		})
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

// Give each grant its own ephemeral group, including shared DNS and the
// restricted CoreDNS-to-API path. Separate frontend and membership keys
// avoid multiplying the number of sources by the number of Services.
func (g *Guard) addPodProxy(tx *knftables.Transaction, policies []TenantPolicy) (serviceSelectors, error) {
	out := serviceSelectors{frontends: []loader.ServiceFrontend{}}
	tx.Add(&knftables.Map{Name: serviceSlots, Type: "ipv4_addr . inet_proto . inet_service . mark : ipv4_addr . inet_service"})
	tx.Add(&knftables.Set{Name: "hairpin_pairs", Type: "ipv4_addr . ipv4_addr"})
	type tuple struct {
		addr     netip.AddrPort
		protocol uint8
	}
	index := make(map[tuple]int)
	hairpins := make(map[netip.Addr]bool)
	for i, policy := range policies {
		if len(policy.Sources) == 0 || len(policy.Backends) == 0 {
			continue
		}
		group := uint32(i + 1)
		for _, source := range policy.Sources {
			out.members = append(out.members, loader.ServiceMember{IP: source.IP, IfIndex: uint32(source.IfIndex), Group: group})
		}
		for _, b := range policy.Backends {
			if !g.serviceCIDR.Contains(b.VIP) || !b.IP.Is4() || !b.IP.IsGlobalUnicast() || g.serviceCIDR.Contains(b.IP) ||
				b.Port == 0 || b.TargetPort == 0 || !supportedProtocol(b.Protocol) {
				return out, fmt.Errorf("invalid Service translation for %s:%d", b.VIP, b.Port)
			}
			proto, name := uint8(unix.IPPROTO_TCP), "tcp"
			if b.Protocol == corev1.ProtocolUDP {
				proto, name = unix.IPPROTO_UDP, "udp"
			}
			key := tuple{netip.AddrPortFrom(b.VIP, b.Port), proto}
			pos, found := index[key]
			if !found {
				pos = len(out.frontends)
				index[key] = pos
				out.frontends = append(out.frontends, loader.ServiceFrontend{VIP: b.VIP, Port: b.Port, Protocol: proto, Group: group})
			}
			f := &out.frontends[pos]
			if f.Group != group || f.Count == loader.ServiceSlotMax {
				return out, fmt.Errorf("ambiguous or oversized Service backend group for %s/%s", key.addr, name)
			}
			f.Count++
			tx.Add(&knftables.Element{Map: serviceSlots,
				Key:   []string{b.VIP.String(), name, strconv.Itoa(int(b.Port)), fmt.Sprintf("%#x", uint32(f.Count)<<slotShift)},
				Value: []string{b.IP.String(), strconv.Itoa(int(b.TargetPort))}})
			if b.localIfIndex > 0 && !hairpins[b.IP] {
				tx.Add(&knftables.Element{Set: "hairpin_pairs", Key: []string{b.IP.String(), b.IP.String()}})
				hairpins[b.IP] = true
			}
		}
	}

	// Only the first packet of a flow traverses the NAT hook. Linux retains
	// the original VIP and handles the reverse tuple, including port reuse.
	tx.Add(&knftables.Chain{Name: podDNAT, Type: knftables.PtrTo(knftables.NATType),
		Hook: knftables.PtrTo(knftables.PreroutingHook), Priority: knftables.PtrTo(knftables.BaseChainPriority("-100"))})
	tx.Add(&knftables.Rule{Chain: podDNAT, Rule: fmt.Sprintf(
		"meta iifgroup %d ip daddr %s meta l4proto { tcp, udp } meta mark & %#x != 0 counter "+
			"dnat ip to ip daddr . meta l4proto . th dport . (meta mark & %#x) map @%s",
		g.podInterfaceGroup, g.serviceCIDR, slotMask, slotMask, serviceSlots)})
	// Clear the transient field on subsequent packets as well.
	tx.Add(&knftables.Rule{Chain: guardPreroute, Rule: fmt.Sprintf(
		"meta iifgroup %d meta mark & %#x != 0 meta mark set meta mark & %#x", g.podInterfaceGroup, slotMask, ^slotMask)})
	// A Pod selected as its own backend must reply through this node.
	tx.Add(&knftables.Chain{Name: podHairpin, Type: knftables.PtrTo(knftables.NATType),
		Hook: knftables.PtrTo(knftables.PostroutingHook), Priority: knftables.PtrTo(knftables.BaseChainPriority("100"))})
	tx.Add(&knftables.Rule{Chain: podHairpin, Rule: fmt.Sprintf(
		"meta iifgroup %d ct direction original ct status dnat ct mark & %#x != 0 ip saddr . ip daddr @hairpin_pairs counter masquerade",
		g.podInterfaceGroup, serviceConntrackMark)})
	return out, nil
}
