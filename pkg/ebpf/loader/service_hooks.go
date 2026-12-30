package loader

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"sync"

	"github.com/cilium/ebpf"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// Keep these ownership markers in sync with hack/install/cleanup-node.sh.
// The route MTU bounds the MSS even though lo itself has a much larger MTU.
const (
	serviceRouteProtocol = 197
	serviceHookPriority  = 19787
	serviceHookHandle    = 0x4d4b
	serviceRouteMTU      = 1450
	hostHookName         = "misokube_svc_host"
	edgeHookName         = "misokube_svc_edge"
	masqHookName         = "misokube_svc_masq"
)

type serviceHookState struct {
	cidr   netip.Prefix
	nodeIP netip.Addr
	extra  []int
	hooks  []serviceHook
	gc     *ebpf.Program
}

var serviceHooks struct {
	sync.Mutex
	active *serviceHookState
}

// EnsureServiceHooks installs loopback ingress and both directions on each
// underlay before directing host requests to lo. Additional interfaces cover
// routes outside the main table. The clsact qdisc remains shared.
func EnsureServiceHooks(cidr netip.Prefix, nodeIP netip.Addr, extraIfIndexes ...int) error {
	if !cidr.IsValid() || !cidr.Addr().Is4() || cidr.Bits() == 0 || cidr != cidr.Masked() ||
		!nodeIP.Is4() || !nodeIP.IsGlobalUnicast() || cidr.Contains(nodeIP) {
		return fmt.Errorf("invalid IPv4 Service CIDR %s or node IP %s", cidr, nodeIP)
	}
	collection, err := loadServiceHooks()
	if err != nil {
		return fmt.Errorf("load Service TC programs: %w", err)
	}
	defer collection.Close()
	if err := reserveExistingReplies(collection.Maps["tc_svc_rev"], collection.Maps["tc_svc_ports"]); err != nil {
		return fmt.Errorf("reserve pinned Service reply tuples: %w", err)
	}
	if err := restoreServiceQuotas(collection.Maps); err != nil {
		return fmt.Errorf("restore Service tenant budgets: %w", err)
	}
	state := &serviceHookState{cidr: cidr, nodeIP: nodeIP, extra: slices.Clone(extraIfIndexes)}
	return state.install(collection)
}

// Older agents pinned the reverse LRU without a separate port map. Adopt
// those keys while the startup guard fences traffic. Preserve any quiet
// periods already started by a previous collector.
func reserveExistingReplies(reverse, ports *ebpf.Map) error {
	var key, owner statusTuple
	it := reverse.Iterate()
	for it.Next(&key, &owner) {
		if err := ensureServiceReservation(ports, key); err != nil {
			return err
		}
	}
	return it.Err()
}

func ensureServiceReservation(ports *ebpf.Map, key statusTuple) error {
	err := ports.Update(key, serviceReservation{}, ebpf.UpdateNoExist)
	if errors.Is(err, ebpf.ErrKeyExist) {
		return nil
	}
	return err
}

func (s *serviceHookState) install(collection *ebpf.Collection) error {
	serviceHooks.Lock()
	defer serviceHooks.Unlock()
	route, exists, hooks, err := s.inspect()
	if err != nil {
		return err
	}
	// plan returns a stable order across route dumps. Keep each direction's
	// program ID independently, even when two hooks share one interface.
	s.hooks = slices.Clone(hooks)
	// Inspect every reserved filter before changing any program. On daemon
	// restart, verify the kernel program as well as the filter's name.
	for i, hook := range hooks {
		prog := collection.Programs[hook.program]
		if prog == nil {
			return fmt.Errorf("missing Service TC program %s", hook.program)
		}
		id, err := serviceProgramID(prog, hook.program)
		if err != nil {
			return err
		}
		s.hooks[i].id = id
		if hook.id != 0 {
			old, err := ebpf.NewProgramFromID(hook.id)
			if err != nil {
				return fmt.Errorf("inspect existing %s program %d: %w", hook.name, hook.id, err)
			}
			_, err = serviceProgramID(old, hook.program)
			old.Close()
			if err != nil {
				return err
			}
		}
	}
	for _, hook := range hooks {
		if err := ensureClsact(hook.index); err != nil {
			return err
		}
		filter := hook.filter(collection.Programs[hook.program].FD())
		attach := netlink.FilterAdd // exclusive creation, never replace a newly occupied slot
		if hook.id != 0 {
			if current, err := hook.currentID(); err != nil || current != hook.id {
				return fmt.Errorf("service hook %s changed on ifindex %d during recovery", hook.name, hook.index)
			}
			attach = netlink.FilterReplace
		}
		if err := attach(filter); err != nil {
			return fmt.Errorf("attach %s to ifindex %d: %w", hook.name, hook.index, err)
		}
	}
	if !exists {
		if err := netlink.RouteAdd(&route); err != nil {
			return fmt.Errorf("install Service route %s: %w", s.cidr, err)
		}
	}
	if err := s.check(); err != nil {
		return err
	}
	if old := serviceHooks.active; old != nil && old.gc != nil {
		old.gc.Close()
	}
	s.gc = collection.DetachProgram("tc_svc_gc")
	serviceHooks.active = s
	return nil
}

// CollectNativeServices runs an unattached program over the same maps as
// the live hooks. Its packet input is unused. It never renews policy.
func CollectNativeServices() error {
	serviceHooks.Lock()
	defer serviceHooks.Unlock()
	s := serviceHooks.active
	if s == nil || s.gc == nil {
		return fmt.Errorf("service flow collector is unavailable")
	}
	return runServiceCollector(s.gc)
}

func runServiceCollector(gc *ebpf.Program) error {
	result, err := gc.Run(&ebpf.RunOptions{Data: make([]byte, 14)})
	if err != nil {
		return fmt.Errorf("collect Service flows: %w", err)
	}
	if netlink.TcAct(result) != netlink.TC_ACT_OK {
		return fmt.Errorf("service map walk failed with result %d", result)
	}
	return nil
}

func serviceProgramID(prog *ebpf.Program, name string) (ebpf.ProgramID, error) {
	info, err := prog.Info()
	if err != nil {
		return 0, fmt.Errorf("read Service program %s: %w", name, err)
	}
	id, ok := info.ID()
	if !ok || id == 0 || info.Type != ebpf.SchedCLS || info.Name != name {
		return 0, fmt.Errorf("expected Service TC program %s, got %q ID %d", name, info.Name, id)
	}
	return id, nil
}

// CheckServiceHooks verifies the actual live kernel IDs, not just the TC
// filter names. Missing routes, replaced interfaces and new default uplinks
// must invalidate health before the next Service policy renewal.
func CheckServiceHooks() error {
	serviceHooks.Lock()
	defer serviceHooks.Unlock()
	if serviceHooks.active == nil {
		return fmt.Errorf("service hooks are not initialized")
	}
	return serviceHooks.active.check()
}

func (s *serviceHookState) check() error {
	_, exists, hooks, err := s.inspect()
	if err != nil {
		return err
	}
	if !exists || len(hooks) != len(s.hooks) {
		return fmt.Errorf("service route %s or underlay changed", s.cidr)
	}
	for i, hook := range hooks {
		if hook.id == 0 || hook != s.hooks[i] {
			return fmt.Errorf("service hook %s missing or replaced on ifindex %d", hook.name, hook.index)
		}
	}
	return nil
}

type serviceHook struct {
	index   int
	parent  uint32
	name    string
	program string
	id      ebpf.ProgramID
}

func (s *serviceHookState) inspect() (netlink.Route, bool, []serviceHook, error) {
	lo, err := netlink.LinkByName("lo")
	if err != nil {
		return netlink.Route{}, false, nil, fmt.Errorf("lookup loopback: %w", err)
	}
	addrs, err := netlink.AddrList(nil, netlink.FAMILY_V4)
	if err != nil {
		return netlink.Route{}, false, nil, fmt.Errorf("list node addresses: %w", err)
	}
	// Include the local table so VIP aliases cannot silently shadow lo.
	routes, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{}, netlink.RT_FILTER_TABLE)
	if err != nil {
		return netlink.Route{}, false, nil, fmt.Errorf("list node routes: %w", err)
	}
	route, exists, hooks, err := s.plan(lo.Attrs().Index, addrs, routes)
	if err != nil {
		return netlink.Route{}, false, nil, err
	}
	for i := range hooks {
		hooks[i].id, err = hooks[i].currentID()
		if err != nil {
			return netlink.Route{}, false, nil, err
		}
	}
	return route, exists, hooks, nil
}

func (s *serviceHookState) plan(lo int, addrs []netlink.Addr, routes []netlink.Route) (netlink.Route, bool, []serviceHook, error) {
	// RTN_LOCAL would make translated replies sourced from a VIP look like
	// locally spoofed traffic. A unicast route still crosses TC ingress on lo.
	route := netlink.Route{
		LinkIndex: lo, Dst: &net.IPNet{IP: s.cidr.Addr().AsSlice(), Mask: net.CIDRMask(s.cidr.Bits(), 32)},
		Src: s.nodeIP.AsSlice(), Table: unix.RT_TABLE_MAIN, Type: unix.RTN_UNICAST, Scope: netlink.SCOPE_LINK,
		Protocol: serviceRouteProtocol, Priority: serviceHookPriority, MTU: serviceRouteMTU,
	}
	var edges []int
	for _, addr := range addrs {
		if addr.IPNet != nil && addr.IP.Equal(route.Src) && addr.LinkIndex != lo {
			edges = append(edges, addr.LinkIndex)
		}
	}
	if len(edges) == 0 {
		return route, false, nil, fmt.Errorf("node IP %s missing from underlay", s.nodeIP)
	}
	edges = append(edges, s.extra...)
	exists := false
	for _, r := range routes {
		if r.Table != unix.RT_TABLE_MAIN && r.Table != unix.RT_TABLE_LOCAL {
			continue
		}
		bits := 0
		if r.Dst != nil {
			bits, _ = r.Dst.Mask.Size()
		}
		if bits == 0 {
			if r.Table == unix.RT_TABLE_MAIN && r.Type == unix.RTN_UNICAST {
				if r.LinkIndex > 0 {
					edges = append(edges, r.LinkIndex)
				}
				for _, hop := range r.MultiPath {
					edges = append(edges, hop.LinkIndex)
				}
			}
			continue
		}
		if bits < s.cidr.Bits() || !route.Dst.Contains(r.Dst.IP) {
			continue
		}
		if !route.Equal(r) || r.MTU != route.MTU || exists {
			return route, false, nil, fmt.Errorf("conflicting route %s for Service CIDR %s", r.String(), s.cidr)
		}
		exists = true
	}
	slices.Sort(edges)
	hooks := []serviceHook{{index: lo, parent: netlink.HANDLE_MIN_INGRESS, name: hostHookName, program: "tc_host_ingress"}}
	for _, index := range slices.Compact(edges) {
		if index <= 0 || index == lo {
			return route, false, nil, fmt.Errorf("invalid Service underlay ifindex %d", index)
		}
		hooks = append(hooks,
			serviceHook{index: index, parent: netlink.HANDLE_MIN_INGRESS, name: edgeHookName, program: "tc_edge_ingress"},
			serviceHook{index: index, parent: netlink.HANDLE_MIN_EGRESS, name: masqHookName, program: "tc_edge_egress"},
		)
	}
	return route, exists, hooks, nil
}

func (hook serviceHook) filter(fd int) *netlink.BpfFilter {
	filter := newTCBpfFilter(hook.index, hook.parent, fd, hook.name)
	filter.Priority, filter.Handle, filter.Protocol = serviceHookPriority, serviceHookHandle, unix.ETH_P_IP
	return filter
}

func (hook serviceHook) currentID() (ebpf.ProgramID, error) {
	link, err := netlink.LinkByIndex(hook.index)
	if err != nil {
		return 0, fmt.Errorf("lookup Service interface %d: %w", hook.index, err)
	}
	filters, err := netlink.FilterList(link, hook.parent)
	if err != nil {
		return 0, fmt.Errorf("list Service filters for %s on %s: %w", hook.name, link.Attrs().Name, err)
	}
	return hook.filterID(filters)
}

func (hook serviceHook) filterID(filters []netlink.Filter) (ebpf.ProgramID, error) {
	var id ebpf.ProgramID
	for _, f := range filters {
		attr := f.Attrs()
		if attr.Priority != serviceHookPriority || (attr.Chain != nil && *attr.Chain != 0) {
			continue
		}
		bpf, ok := f.(*netlink.BpfFilter)
		if !ok || attr.Handle != serviceHookHandle || attr.LinkIndex != hook.index ||
			attr.Parent != hook.parent || attr.Protocol != unix.ETH_P_IP ||
			bpf.Name != hook.name || !bpf.DirectAction || bpf.Id <= 0 || id != 0 {
			return 0, fmt.Errorf("foreign TC filter at priority %d on ifindex %d for %s", serviceHookPriority, hook.index, hook.name)
		}
		id = ebpf.ProgramID(bpf.Id)
	}
	return id, nil
}
