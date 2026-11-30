package servicepolicy

import (
	"context"
	"fmt"
	"net/netip"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/knftables"
)

const (
	guardTable      = "misokube_service"
	guardPreroute   = "prerouting"
	guardAuthorize  = "authorize"
	guardReplies    = "authorize_reply"
	guardGeneration = "authorize_generation"
	generationMap   = "service_generations"
	// Keep this bit in sync with SERVICE_CONNTRACK_MARK in service_reply.h.
	serviceConntrackMark uint32 = 1 << 30
	// Bits 16–29 carry the allocation generation. Leave the low bits and bit 31 alone.
	serviceGenerationMask = serviceConntrackMark | maxGeneration<<generationShift
)

// Guard authorizes incoming Service packets after kube-proxy selects a backend.
// Host routing and kube-proxy's address translation work independently of it.
type Guard struct {
	nft               knftables.Interface
	serviceCIDR       netip.Prefix
	podInterfaceGroup uint32
	generations       generationStorage
}

func NewGuard(serviceCIDR netip.Prefix, podInterfaceGroup uint32, generations generationStorage) (*Guard, error) {
	if !serviceCIDR.IsValid() || !serviceCIDR.Addr().Is4() {
		return nil, fmt.Errorf("service guard: Service CIDR must be IPv4")
	}
	if podInterfaceGroup == 0 {
		return nil, fmt.Errorf("service guard: Pod interface group must be nonzero")
	}
	if generations == nil {
		return nil, fmt.Errorf("service guard: generation storage is required")
	}
	nft, err := knftables.New(knftables.IPv4Family, guardTable)
	if err != nil {
		return nil, fmt.Errorf("service guard: initialize nftables: %w", err)
	}
	return &Guard{nft: nft, serviceCIDR: serviceCIDR.Masked(), podInterfaceGroup: podInterfaceGroup, generations: generations}, nil
}

// Replace installs the complete current snapshot in one nftables transaction.
// An empty snapshot denies managed Pod access to Service frontends and drops
// tracked Service replies until the Kubernetes caches have reconciled.
func (g *Guard) Replace(ctx context.Context, policies []TenantPolicy) error {
	allocations := make(map[netip.Addr]allocationIdentity)
	for _, policy := range policies {
		if len(policy.Sources) == 0 {
			continue
		}
		for _, backend := range policy.Backends {
			if backend.allocation.ServiceUID == "" {
				return fmt.Errorf("service guard: missing allocation identity for %s", backend.VIP)
			}
			if previous, exists := allocations[backend.VIP]; exists && previous != backend.allocation {
				return fmt.Errorf("service guard: conflicting allocation identities for %s", backend.VIP)
			}
			allocations[backend.VIP] = backend.allocation
		}
	}
	generations, err := serviceGenerations(ctx, g.generations, allocations)
	if err != nil {
		return fmt.Errorf("service guard: prepare allocation generations: %w", err)
	}

	tx := g.nft.NewTransaction()
	// Ensure the table exists before deleting it, then recreate it in the same
	// transaction so withdrawn sets and elements cannot survive a reconciliation.
	tx.Add(&knftables.Table{})
	tx.Delete(&knftables.Table{})
	tx.Add(&knftables.Table{})
	tx.Add(&knftables.Chain{
		Name:     guardPreroute,
		Type:     knftables.PtrTo(knftables.FilterType),
		Hook:     knftables.PtrTo(knftables.PreroutingHook),
		Priority: knftables.PtrTo(knftables.BaseChainPriority("-90")),
	})
	tx.Add(&knftables.Chain{Name: guardAuthorize})
	tx.Add(&knftables.Chain{Name: guardReplies})
	addGenerationPolicy(tx, generations)
	tx.Add(&knftables.Rule{
		Chain: guardPreroute,
		Rule:  fmt.Sprintf("ct direction reply ct status dnat ct mark & %#x != 0 jump %s", serviceConntrackMark, guardReplies),
	})
	tx.Add(&knftables.Rule{
		Chain: guardPreroute,
		Rule:  fmt.Sprintf("meta iifgroup %d jump %s", g.podInterfaceGroup, guardAuthorize),
	})
	tx.Add(&knftables.Rule{Chain: guardAuthorize, Rule: "ct direction reply return"})
	for i, policy := range policies {
		if len(policy.Sources) == 0 || len(policy.Backends) == 0 {
			continue
		}
		g.addTenantPolicy(tx, i, policy)
	}
	tx.Add(&knftables.Rule{
		Chain: guardAuthorize,
		Rule:  "ct direction original ct status dnat counter drop",
	})
	tx.Add(&knftables.Rule{
		Chain: guardAuthorize,
		Rule:  fmt.Sprintf("ip daddr %s counter drop", g.serviceCIDR),
	})
	tx.Add(&knftables.Rule{
		Chain: guardAuthorize,
		Rule:  fmt.Sprintf("ct direction original ct original ip daddr %s counter drop", g.serviceCIDR),
	})
	// Keep the mark on revoked flows so TC continues sending their replies here
	// for the lifetime of the conntrack entry.
	tx.Add(&knftables.Rule{Chain: guardReplies, Rule: "counter drop"})
	if err := g.nft.Run(ctx, tx); err != nil {
		return fmt.Errorf("service guard: replace nftables policy: %w", err)
	}
	return nil
}

func addGenerationPolicy(tx *knftables.Transaction, generations map[netip.Addr]uint16) {
	tx.Add(&knftables.Chain{Name: guardGeneration})
	tx.Add(&knftables.Map{Name: generationMap, Type: "ipv4_addr : verdict"})
	tx.Add(&knftables.Rule{Chain: guardGeneration, Rule: "ct original ip daddr vmap @" + generationMap})
	tx.Add(&knftables.Rule{Chain: guardGeneration, Rule: "counter drop"})
	added := make(map[uint16]bool)
	for vip, generation := range generations {
		chain := fmt.Sprintf("generation_%d", generation)
		if !added[generation] {
			addGenerationChain(tx, chain, serviceConntrackMark|uint32(generation)<<generationShift)
			added[generation] = true
		}
		tx.Add(&knftables.Element{Map: generationMap, Key: []string{vip.String()}, Value: []string{"goto " + chain}})
	}
}

func addGenerationChain(tx *knftables.Transaction, chain string, mark uint32) {
	tx.Add(&knftables.Chain{Name: chain})
	tx.Add(&knftables.Rule{
		Chain: chain,
		Rule:  fmt.Sprintf("ct mark & %#x == %#x counter return", serviceGenerationMask, mark),
	})
	// A previous mark or a confirmed entry cannot receive a new allocation tag.
	// In particular, unacknowledged UDP can remain in ct state new across reuse.
	tx.Add(&knftables.Rule{
		Chain: chain,
		Rule: fmt.Sprintf("ct direction original ct status & confirmed == 0 ct mark & %#x == 0 "+
			"ct mark set ct mark | %#x counter return", serviceGenerationMask, mark),
	})
	tx.Add(&knftables.Rule{Chain: chain, Rule: "counter drop"})
}

func (g *Guard) addTenantPolicy(tx *knftables.Transaction, index int, policy TenantPolicy) {
	sources := fmt.Sprintf("sources_%d", index)
	replySources := fmt.Sprintf("reply_sources_%d", index)
	backends := fmt.Sprintf("backends_%d", index)
	tx.Add(&knftables.Set{Name: sources, Type: "iface_index . ipv4_addr"})
	tx.Add(&knftables.Set{Name: replySources, Type: "ipv4_addr"})
	tx.Add(&knftables.Set{Name: backends, Type: "ipv4_addr . inet_proto . inet_service . ipv4_addr . inet_service"})
	seen := make(map[netip.Addr]struct{}, len(policy.Sources))
	for _, source := range policy.Sources {
		if source.IfIndex <= 0 || !source.IP.Is4() {
			continue
		}
		tx.Add(&knftables.Element{Set: sources, Key: []string{strconv.Itoa(source.IfIndex), source.IP.String()}})
		if _, exists := seen[source.IP]; !exists {
			tx.Add(&knftables.Element{Set: replySources, Key: []string{source.IP.String()}})
			seen[source.IP] = struct{}{}
		}
	}
	for _, backend := range policy.Backends {
		if !g.serviceCIDR.Contains(backend.VIP) || !backend.IP.Is4() || backend.Port == 0 || backend.TargetPort == 0 {
			continue
		}
		var protocol string
		switch backend.Protocol {
		case corev1.ProtocolTCP:
			protocol = "tcp"
		case corev1.ProtocolUDP:
			protocol = "udp"
		default:
			continue
		}
		tx.Add(&knftables.Element{Set: backends, Key: []string{
			backend.VIP.String(), protocol, strconv.Itoa(int(backend.Port)),
			backend.IP.String(), strconv.Itoa(int(backend.TargetPort)),
		}})
	}
	tx.Add(&knftables.Rule{
		Chain: guardAuthorize,
		Rule: fmt.Sprintf("ct direction original ct status dnat meta l4proto { tcp, udp } "+
			"iif . ip saddr @%s ct original ip daddr . meta l4proto . ct original proto-dst . ip daddr . th dport @%s "+
			"goto %s", sources, backends, guardGeneration),
	})
	tx.Add(&knftables.Rule{
		Chain: guardReplies,
		Rule: fmt.Sprintf("meta l4proto { tcp, udp } ct original ip saddr @%s "+
			"ct original ip daddr . meta l4proto . ct original proto-dst . ct reply ip saddr . ct reply proto-src @%s goto %s",
			replySources, backends, guardGeneration),
	})
}
