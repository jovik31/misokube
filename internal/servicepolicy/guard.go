package servicepolicy

import (
	"context"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/knftables"
)

const (
	guardTable      = "misokube_service"
	guardPreroute   = "prerouting"
	guardForward    = "forward"
	guardAuthorize  = "authorize"
	guardDNAT       = "authorize_dnat"
	guardReplies    = "authorize_reply"
	requestGrants   = "request_grants"
	replyGrants     = "reply_grants"
	localReplyCheck = "local_reply_check"
	localBackends   = "local_backends"
	localClients    = "local_clients"
	guardGeneration = "authorize_generation"
	generationMap   = "service_generations"
	sourceLeaseSet  = "fresh_sources"
	policyLease     = 45 * time.Second
	// Keep this bit in sync with SERVICE_CONNTRACK_MARK in service_reply.h.
	serviceConntrackMark uint32 = 1 << 30
	// Bits 16–29 carry the allocation generation. Leave the low bits and bit 31 alone.
	serviceGenerationMask = serviceConntrackMark | maxGeneration<<generationShift
	// TC sets this packet mark after authorizing a managed Pod pair.
	podForwardMark uint32 = 1 << 29
	// Local to the receiver, from tc_node_ingress to prerouting only.
	vxlanIngressMark uint32 = 1 << 28
)

// Guard checks Service grants after backend selection and verifies
// Linux forwarding for TC-authorized Pod traffic.
type Guard struct {
	nft               knftables.Interface
	serviceCIDR       netip.Prefix
	podInterfaceGroup uint32
	vxlanInterface    string
	generations       generationStorage
	selectBackends    selectorPublisher
	checkSelectors    func() error
}

func NewGuard(serviceCIDR netip.Prefix, podInterfaceGroup uint32, vxlanInterface string, generations generationStorage) (*Guard, error) {
	if !serviceCIDR.IsValid() || !serviceCIDR.Addr().Is4() {
		return nil, fmt.Errorf("service guard: Service CIDR must be IPv4")
	}
	if podInterfaceGroup == 0 {
		return nil, fmt.Errorf("service guard: Pod interface group must be nonzero")
	}
	if vxlanInterface == "" {
		return nil, fmt.Errorf("service guard: VXLAN interface name is required")
	}
	if generations == nil {
		return nil, fmt.Errorf("service guard: generation storage is required")
	}
	nft, err := knftables.New(knftables.IPv4Family, guardTable)
	if err != nil {
		return nil, fmt.Errorf("service guard: initialize nftables: %w", err)
	}
	return &Guard{nft: nft, serviceCIDR: serviceCIDR.Masked(), podInterfaceGroup: podInterfaceGroup,
		vxlanInterface: vxlanInterface, generations: generations}, nil
}

// Replace installs the complete current snapshot in one nftables transaction.
// An empty snapshot denies managed Pod access to Service frontends and drops
// tracked Service replies until the Kubernetes caches have reconciled. The
// returned VIPs were withheld because their generation space was exhausted.
func (g *Guard) Replace(ctx context.Context, policy Policy) (map[string]struct{}, error) {
	lifetimes := make(map[netip.Addr]serviceLifetime)
	for _, policy := range policy.Services {
		if len(policy.Sources) == 0 {
			continue
		}
		for _, backend := range policy.Backends {
			if backend.allocation.ServiceUID == "" {
				return nil, fmt.Errorf("service guard: missing allocation identity for %s", backend.VIP)
			}
			lifetime, exists := lifetimes[backend.VIP]
			if exists && lifetime.allocation != backend.allocation {
				return nil, fmt.Errorf("service guard: conflicting allocation identities for %s", backend.VIP)
			}
			if !exists {
				lifetime = serviceLifetime{allocation: backend.allocation, backends: make(map[netip.Addr]types.UID)}
				lifetimes[backend.VIP] = lifetime
			}
			if backend.PodUID != "" {
				if uid, ok := lifetime.backends[backend.IP]; ok && uid != backend.PodUID {
					return nil, fmt.Errorf("service guard: conflicting backend identities for %s via %s", backend.VIP, backend.IP)
				}
				lifetime.backends[backend.IP] = backend.PodUID
			}
		}
	}
	generations, err := serviceGenerations(ctx, g.generations, lifetimes)
	if err != nil {
		return nil, fmt.Errorf("service guard: prepare allocation generations: %w", err)
	}
	var exhausted map[string]struct{}
	if len(generations) != len(lifetimes) {
		exhausted = make(map[string]struct{}, len(lifetimes)-len(generations))
		for vip := range lifetimes {
			if _, active := generations[vip]; !active {
				exhausted[vip.String()] = struct{}{}
			}
		}
		policy.Services = slices.Clone(policy.Services)
		for i := range policy.Services {
			grant := &policy.Services[i]
			grant.Backends = slices.DeleteFunc(slices.Clone(grant.Backends), func(backend Backend) bool {
				_, active := generations[backend.VIP]
				return !active
			})
		}
	}

	tx := g.nft.NewTransaction()
	// Ensure the table exists before deleting it, then recreate it in the same
	// transaction so withdrawn sets and elements cannot survive a reconciliation.
	tx.Add(&knftables.Table{})
	tx.Delete(&knftables.Table{})
	tx.Add(&knftables.Table{})
	// Fail closed even before userspace notices TC or link replacement.
	// Check before conntrack, including packets from established flows.
	const tunnel = "vxlan_ingress"
	tx.Add(&knftables.Chain{
		Name: tunnel, Type: knftables.PtrTo(knftables.FilterType),
		Hook: knftables.PtrTo(knftables.PreroutingHook), Priority: knftables.PtrTo(knftables.BaseChainPriority("-310")),
	})
	tx.Add(&knftables.Rule{Chain: tunnel, Rule: fmt.Sprintf(
		"iifname %q meta mark & %#x == 0 counter drop", g.vxlanInterface, vxlanIngressMark)})
	tx.Add(&knftables.Rule{Chain: tunnel, Rule: fmt.Sprintf(
		"iifname %q meta mark set meta mark & %#x", g.vxlanInterface, ^vxlanIngressMark)})
	tx.Add(&knftables.Chain{
		Name:     guardPreroute,
		Type:     knftables.PtrTo(knftables.FilterType),
		Hook:     knftables.PtrTo(knftables.PreroutingHook),
		Priority: knftables.PtrTo(knftables.BaseChainPriority("-90")),
	})
	tx.Add(&knftables.Chain{Name: guardAuthorize})
	tx.Add(&knftables.Chain{Name: guardDNAT})
	tx.Add(&knftables.Chain{Name: guardReplies})
	addDecisionChains(tx)
	tx.Add(&knftables.Set{Name: sourceLeaseSet, Type: "ipv4_addr", Timeout: knftables.PtrTo(policyLease)})
	addFreshSources(tx, policy.Sources)
	tx.Add(&knftables.Rule{Chain: guardAuthorize, Rule: "ip saddr != @" + sourceLeaseSet + " goto " + dropSourceLease})
	tx.Add(&knftables.Rule{Chain: guardReplies, Rule: "ct original ip saddr != @" + sourceLeaseSet + " goto " + dropSourceLease})
	addGenerationPolicy(tx, generations)
	tx.Add(&knftables.Chain{Name: authorizeRequest})
	tx.Add(&knftables.Rule{Chain: authorizeRequest, Rule: "jump " + guardGeneration})
	tx.Add(&knftables.Rule{Chain: authorizeRequest, Rule: "counter return"})
	g.addLocalBackendPolicy(tx, policy.Services)
	var selectors serviceSelectors
	if g.selectBackends != nil {
		selectors, err = g.addPodProxy(tx, policy.Services)
		if err != nil {
			return nil, err
		}
		if err := g.addHostProxy(ctx, tx, policy.host); err != nil {
			return nil, err
		}
		blockPodNodePorts(tx, policy.nodeIPs, policy.host)
	}
	g.addLocalServiceReplies(tx, policy.Sources)
	tx.Add(&knftables.Rule{
		Chain: guardPreroute,
		Rule:  fmt.Sprintf("ct direction reply ct status dnat ct mark & %#x != 0 jump %s", serviceConntrackMark, guardReplies),
	})
	tx.Add(&knftables.Rule{
		Chain: guardPreroute,
		Rule:  fmt.Sprintf("meta iifgroup %d jump %s", g.podInterfaceGroup, guardAuthorize),
	})
	tx.Add(&knftables.Rule{Chain: guardAuthorize, Rule: "ct direction reply return"})
	// Classify translated requests once. Direct Pod traffic must still pass
	// both VIP checks, conntrack and the live output-interface guard, but
	// its cost should not include one rule per tenant with Service grants.
	tx.Add(&knftables.Rule{Chain: guardAuthorize, Rule: "ct direction original ct status dnat goto " + guardDNAT})
	g.addGrants(tx, policy.Services)
	g.addDropAttribution(tx, policy.observed)
	// Use goto throughout. An unmatched DNAT must reach a terminal denial
	// even when the grant list is empty or the source allows legacy egress.
	tx.Add(&knftables.Rule{Chain: guardDNAT, Rule: "goto " + classifyDNAT})
	tx.Add(&knftables.Rule{
		Chain: guardAuthorize,
		Rule:  fmt.Sprintf("ip daddr %s goto %s", g.serviceCIDR, classifyVIP),
	})
	tx.Add(&knftables.Rule{
		Chain: guardAuthorize,
		Rule:  fmt.Sprintf("ct direction original ct original ip daddr %s goto %s", g.serviceCIDR, classifyVIP),
	})
	g.addPodForwarding(tx)
	addEgress(tx, policy)
	// Keep the mark on revoked flows so TC continues sending their replies here
	// for the lifetime of the conntrack entry.
	tx.Add(&knftables.Rule{Chain: guardReplies, Rule: "goto " + dropReplyGrant})
	if err := g.nft.Run(ctx, tx); err != nil {
		return nil, fmt.Errorf("service guard: replace nftables policy: %w", err)
	}
	// Publish only after the new guard is enforcing the full tuples. A
	// packet carrying an old slot can only select a currently allowed row.
	// The empty deny-only transaction also runs if the BPF pin is lost.
	if g.selectBackends != nil {
		if err := g.selectBackends(selectors.frontends, selectors.members); err != nil {
			return nil, fmt.Errorf("publish eBPF Service selectors: %w", err)
		}
	}
	return exhausted, nil
}

// Let TC-authorized TCP and UDP flows use Linux conntrack. Match the live
// route to a managed local veth or, for locally originated traffic, the tunnel.
func (g *Guard) addPodForwarding(tx *knftables.Transaction) {
	marked := fmt.Sprintf("meta mark & %#x != 0", podForwardMark)
	clearMark := fmt.Sprintf("meta mark set meta mark & %#x counter return", ^podForwardMark)
	tx.Add(&knftables.Rule{Chain: guardAuthorize, Rule: "ct state { new, established } " + marked + " counter return"})
	tx.Add(&knftables.Rule{Chain: guardForward, Rule: fmt.Sprintf(
		"%s ip daddr . oif . oifname @%s %s", marked, localClients, clearMark)})
	tx.Add(&knftables.Rule{Chain: guardForward, Rule: fmt.Sprintf(
		"%s meta iifgroup %d oifname %q %s", marked, g.podInterfaceGroup, g.vxlanInterface, clearMark)})
	tx.Add(&knftables.Rule{Chain: guardForward, Rule: marked + " counter drop"})
}

// A reply to a managed client must leave through the veth associated with
// that client in the policy snapshot, even if Linux has a route to a newer Pod.
func (g *Guard) addLocalServiceReplies(tx *knftables.Transaction, sources []Source) {
	tx.Add(&knftables.Set{Name: localClients, Type: "ipv4_addr . iface_index . ifname"})
	for _, source := range sources {
		if source.IfIndex > 0 && source.IfName != "" && source.IP.Is4() {
			tx.Add(&knftables.Element{Set: localClients, Key: []string{
				source.IP.String(), strconv.Itoa(source.IfIndex), strconv.Quote(source.IfName),
			}})
		}
	}
	markedReply := fmt.Sprintf("ct direction reply ct status dnat ct mark & %#x != 0", serviceConntrackMark)
	tx.Add(&knftables.Rule{Chain: guardForward, Rule: fmt.Sprintf(
		"%s ct original ip saddr . oif . oifname @%s goto %s", markedReply, localClients, guardGeneration)})
	tx.Add(&knftables.Rule{Chain: guardForward, Rule: markedReply + " goto " + dropInterface})
}

// Check the selected local veth after routing. A reused Pod IP then cannot
// inherit the previous veth's authorization while the VIP rules are stale.
func (g *Guard) addLocalBackendPolicy(tx *knftables.Transaction, policies []TenantPolicy) {
	tx.Add(&knftables.Chain{
		Name: guardForward, Type: knftables.PtrTo(knftables.FilterType),
		Hook: knftables.PtrTo(knftables.ForwardHook), Priority: knftables.PtrTo(knftables.BaseChainPriority("-90")),
	})
	tx.Add(&knftables.Chain{Name: localReplyCheck})
	tx.Add(&knftables.Set{Name: localBackends, Type: "ipv4_addr . ipv4_addr . iface_index . ifname"})
	seen := make(map[[4]string]bool)
	for _, policy := range policies {
		for _, backend := range policy.Backends {
			if backend.localIfIndex <= 0 || backend.localIfName == "" {
				continue
			}
			key := [4]string{backend.VIP.String(), backend.IP.String(),
				strconv.Itoa(backend.localIfIndex), strconv.Quote(backend.localIfName)}
			if !seen[key] {
				tx.Add(&knftables.Element{Set: localBackends, Key: key[:]})
				seen[key] = true
			}
		}
	}
	local := fmt.Sprintf("meta iifgroup %d meta oifgroup %d ct direction original ct status dnat",
		g.podInterfaceGroup, g.podInterfaceGroup)
	tx.Add(&knftables.Rule{Chain: guardForward, Rule: fmt.Sprintf(
		"%s ct mark & %#x != 0 ct original ip daddr . ip daddr . oif . oifname @%s goto %s",
		local, serviceConntrackMark, localBackends, guardGeneration)})
	tx.Add(&knftables.Rule{Chain: guardForward, Rule: local + " goto " + dropInterface})
	tx.Add(&knftables.Rule{Chain: guardReplies, Rule: fmt.Sprintf(
		"meta iifgroup %d jump %s", g.podInterfaceGroup, localReplyCheck)})
	tx.Add(&knftables.Rule{Chain: localReplyCheck, Rule: "ct original ip daddr . ip saddr . iif . iifname @" + localBackends + " return"})
	tx.Add(&knftables.Rule{Chain: localReplyCheck, Rule: "goto " + dropInterface})
}

// Renew refreshes the kernel lease without resetting the packet counters.
func (g *Guard) Renew(ctx context.Context, sources []Source) error {
	tx := g.nft.NewTransaction()
	if g.selectBackends != nil {
		if err := g.checkSelectors(); err != nil {
			return fmt.Errorf("check eBPF Service selectors: %w", err)
		}
		renewHostProxy(tx)
	}
	tx.Flush(&knftables.Set{Name: sourceLeaseSet})
	addFreshSources(tx, sources)
	return g.nft.Run(ctx, tx)
}

func addFreshSources(tx *knftables.Transaction, sources []Source) {
	for _, source := range sources {
		tx.Add(&knftables.Element{Set: sourceLeaseSet, Key: []string{source.IP.String()}})
	}
}

func addEgress(tx *knftables.Transaction, policy Policy) {
	const legacy = "legacy_egress"
	const hostAPI = "vcluster_host_api"
	tx.Add(&knftables.Set{Name: legacy, Type: "iface_index . ipv4_addr"})
	tx.Add(&knftables.Set{Name: hostAPI, Type: "iface_index . ipv4_addr . ipv4_addr . inet_service"})
	for _, source := range policy.LegacyEgress {
		tx.Add(&knftables.Element{Set: legacy, Key: []string{strconv.Itoa(source.IfIndex), source.IP.String()}})
	}
	for _, client := range policy.HostAPI {
		tx.Add(&knftables.Element{Set: hostAPI, Key: []string{strconv.Itoa(client.Source.IfIndex), client.Source.IP.String(),
			client.Destination.Addr().String(), strconv.Itoa(int(client.Destination.Port()))}})
	}
	tx.Add(&knftables.Rule{Chain: guardAuthorize, Rule: "iif . ip saddr @" + legacy + " counter return"})
	tx.Add(&knftables.Rule{Chain: guardAuthorize,
		Rule: "meta l4proto tcp iif . ip saddr . ip daddr . tcp dport @" + hostAPI + " counter return"})
	tx.Add(&knftables.Rule{Chain: guardAuthorize, Rule: "counter drop"})
}

func addGenerationPolicy(tx *knftables.Transaction, generations map[netip.Addr]uint16) {
	tx.Add(&knftables.Chain{Name: guardGeneration})
	tx.Add(&knftables.Map{Name: generationMap, Type: "ipv4_addr : verdict"})
	tx.Add(&knftables.Rule{Chain: guardGeneration, Rule: "ct original ip daddr vmap @" + generationMap})
	tx.Add(&knftables.Rule{Chain: guardGeneration, Rule: "goto " + dropNoGeneration})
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
	tx.Add(&knftables.Rule{Chain: chain, Rule: "goto " + dropStaleGeneration})
}

// Single-VIP groups can share sets when no other grant includes their VIP.
// Both source keys then include the original VIP. Multi-VIP groups retain
// their own sets to avoid expanding a source × VIP product.
const byVIP = "by_vip"

func (g *Guard) addGrants(tx *knftables.Transaction, policies []TenantPolicy) {
	owner := make(map[netip.Addr]int)
	for i, policy := range policies {
		if len(policy.Sources) == 0 {
			continue
		}
		for _, b := range policy.Backends {
			if prev, exists := owner[b.VIP]; exists && prev != i {
				owner[b.VIP] = -1
			} else {
				owner[b.VIP] = i
			}
		}
	}

	grants := make(map[netip.Addr][]string)
	created := make(map[string]bool)
	for i, policy := range policies {
		if len(policy.Sources) == 0 || len(policy.Backends) == 0 {
			continue
		}
		id := strconv.Itoa(i)
		vip := policy.Backends[0].VIP
		if owner[vip] == i && !slices.ContainsFunc(policy.Backends, func(b Backend) bool { return b.VIP != vip }) {
			id = byVIP
		}
		if !created[id] {
			addGrantSets(tx, id)
			created[id] = true
		}
		g.addGrantElements(tx, id, policy, grants)
	}
	addGrantDispatch(tx, grants)
}

func addGrantSets(tx *knftables.Transaction, id string) {
	suffix := ""
	if id == byVIP {
		suffix = " . ipv4_addr"
	}
	tx.Add(&knftables.Set{Name: "sources_" + id, Type: "iface_index . ipv4_addr" + suffix})
	tx.Add(&knftables.Set{Name: "reply_sources_" + id, Type: "ipv4_addr" + suffix})
	tx.Add(&knftables.Set{Name: "backends_" + id, Type: "ipv4_addr . inet_proto . inet_service . ipv4_addr . inet_service"})
	tx.Add(&knftables.Set{Name: "frontends_" + id, Type: "ipv4_addr . inet_proto . inet_service"})
}

func (g *Guard) addGrantElements(tx *knftables.Transaction, id string, policy TenantPolicy, grants map[netip.Addr][]string) {
	seen := make(map[netip.Addr]struct{}, len(policy.Sources))
	for _, source := range policy.Sources {
		if source.IfIndex <= 0 || !source.IP.Is4() {
			continue
		}
		key := []string{strconv.Itoa(source.IfIndex), source.IP.String()}
		if id == byVIP {
			key = append(key, policy.Backends[0].VIP.String())
		}
		tx.Add(&knftables.Element{Set: "sources_" + id, Key: key})
		if _, exists := seen[source.IP]; !exists {
			tx.Add(&knftables.Element{Set: "reply_sources_" + id, Key: key[1:]})
			seen[source.IP] = struct{}{}
		}
	}
	seenFrontends := make(map[[3]string]bool)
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
		// Each policy is visited once, even when it has multiple ports or
		// backends for this VIP. Index only tuples we actually publish.
		indices := grants[backend.VIP]
		if len(indices) == 0 || indices[len(indices)-1] != id {
			grants[backend.VIP] = append(indices, id)
		}
		frontend := [3]string{backend.VIP.String(), protocol, strconv.Itoa(int(backend.Port))}
		if !seenFrontends[frontend] {
			tx.Add(&knftables.Element{Set: "frontends_" + id, Key: frontend[:]})
			seenFrontends[frontend] = true
		}
		tx.Add(&knftables.Element{Set: "backends_" + id, Key: append(frontend[:], backend.IP.String(), strconv.Itoa(int(backend.TargetPort)))})
	}
}

// The original VIP selects candidate grants in both directions. It never
// authorizes a packet. VIPs with the same grants share a pair of chains.
func addGrantDispatch(tx *knftables.Transaction, grants map[netip.Addr][]string) {
	if len(grants) == 0 {
		return
	}
	tx.Add(&knftables.Map{Name: requestGrants, Type: "ipv4_addr : verdict"})
	tx.Add(&knftables.Map{Name: replyGrants, Type: "ipv4_addr : verdict"})
	tx.Add(&knftables.Rule{Chain: guardDNAT, Rule: "ct original ip daddr vmap @" + requestGrants})
	tx.Add(&knftables.Rule{Chain: guardReplies, Rule: "ct original ip daddr vmap @" + replyGrants})

	chains := make(map[string]int)
	for _, vip := range slices.SortedFunc(maps.Keys(grants), netip.Addr.Compare) {
		indices := grants[vip]
		key := fmt.Sprint(indices)
		id, exists := chains[key]
		if !exists {
			id = len(chains)
			chains[key] = id
		}
		request, reply := fmt.Sprintf("request_%d", id), fmt.Sprintf("reply_%d", id)
		if !exists {
			addGrantChains(tx, request, reply, indices)
		}
		tx.Add(&knftables.Element{Map: requestGrants, Key: []string{vip.String()}, Value: []string{"goto " + request}})
		tx.Add(&knftables.Element{Map: replyGrants, Key: []string{vip.String()}, Value: []string{"goto " + reply}})
	}
}

func addGrantChains(tx *knftables.Transaction, request, reply string, indices []string) {
	tx.Add(&knftables.Chain{Name: request})
	tx.Add(&knftables.Chain{Name: reply})
	// Keep each source set paired with its own backend set. Combining two
	// grants for a shared VIP could authorize a source for the other backend.
	suffix := ""
	if indices[0] == byVIP {
		suffix = " . ct original ip daddr"
	}
	for _, i := range indices {
		tx.Add(&knftables.Rule{
			Chain: request,
			Rule: fmt.Sprintf("meta l4proto { tcp, udp } "+
				"iif . ip saddr%s @sources_%s ct original ip daddr . meta l4proto . ct original proto-dst . ip daddr . th dport @backends_%s "+
				"goto %s", suffix, i, i, authorizeRequest),
		})
		tx.Add(&knftables.Rule{
			Chain: reply,
			Rule: fmt.Sprintf("meta l4proto { tcp, udp } ct original ip saddr%s @reply_sources_%s "+
				"ct original ip daddr . meta l4proto . ct original proto-dst . ct reply ip saddr . ct reply proto-src @backends_%s goto %s",
				suffix, i, i, guardGeneration),
		})
	}
	// Attribute a backend mismatch only after all candidate grants failed.
	for _, i := range indices {
		tx.Add(&knftables.Rule{
			Chain: request,
			Rule: fmt.Sprintf("meta l4proto { tcp, udp } iif . ip saddr%s @sources_%s "+
				"ct original ip daddr . meta l4proto . ct original proto-dst @frontends_%s goto %s", suffix, i, i, dropBackend),
		})
	}
	tx.Add(&knftables.Rule{Chain: request, Rule: "goto " + classifyDNAT})
	tx.Add(&knftables.Rule{Chain: reply, Rule: "goto " + dropReplyGrant})
}
