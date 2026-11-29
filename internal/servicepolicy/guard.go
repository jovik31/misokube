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
	guardTable     = "misokube_service"
	guardPreroute  = "prerouting"
	guardAuthorize = "authorize"
	guardReplies   = "authorize_reply"
	// Keep this bit in sync with SERVICE_CONNTRACK_MARK in service_reply.h.
	serviceConntrackMark uint32 = 1 << 30
)

// Guard authorizes incoming Service packets after kube-proxy selects a backend.
// Host routing and kube-proxy's address translation work independently of it.
type Guard struct {
	nft               knftables.Interface
	serviceCIDR       netip.Prefix
	podInterfaceGroup uint32
}

func NewGuard(serviceCIDR netip.Prefix, podInterfaceGroup uint32) (*Guard, error) {
	if !serviceCIDR.IsValid() || !serviceCIDR.Addr().Is4() {
		return nil, fmt.Errorf("service guard: Service CIDR must be IPv4")
	}
	if podInterfaceGroup == 0 {
		return nil, fmt.Errorf("service guard: Pod interface group must be nonzero")
	}
	nft, err := knftables.New(knftables.IPv4Family, guardTable)
	if err != nil {
		return nil, fmt.Errorf("service guard: initialize nftables: %w", err)
	}
	return &Guard{nft: nft, serviceCIDR: serviceCIDR.Masked(), podInterfaceGroup: podInterfaceGroup}, nil
}

// Replace installs the complete current snapshot in one nftables transaction.
// An empty snapshot denies managed Pod access to Service frontends and drops
// tracked Service replies until the Kubernetes caches have reconciled.
func (g *Guard) Replace(ctx context.Context, policies []TenantPolicy) error {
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
			"ct mark set ct mark | %#x counter return", sources, backends, serviceConntrackMark),
	})
	tx.Add(&knftables.Rule{
		Chain: guardReplies,
		Rule: fmt.Sprintf("meta l4proto { tcp, udp } ct original ip saddr @%s "+
			"ct original ip daddr . meta l4proto . ct original proto-dst . ct reply ip saddr . ct reply proto-src @%s counter return",
			replySources, backends),
	})
}
