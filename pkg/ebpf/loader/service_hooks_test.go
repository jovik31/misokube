package loader

import (
	"net"
	"net/netip"
	"os"
	"slices"
	"testing"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/asm"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

func serviceHookFixture() (*serviceHookState, []netlink.Addr) {
	s := &serviceHookState{cidr: netip.MustParsePrefix("10.96.0.0/12"), nodeIP: netip.MustParseAddr("192.0.2.1")}
	addrs := []netlink.Addr{{LinkIndex: 2, IPNet: &net.IPNet{IP: s.nodeIP.AsSlice(), Mask: net.CIDRMask(24, 32)}}}
	return s, addrs
}

func TestServiceHookPlan(t *testing.T) {
	s, addrs := serviceHookFixture()
	s.extra = []int{8, 2}
	routes := []netlink.Route{
		{Table: unix.RT_TABLE_MAIN, Type: unix.RTN_UNICAST, LinkIndex: 2},
		{Table: unix.RT_TABLE_MAIN, Type: unix.RTN_UNICAST, Dst: &net.IPNet{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)},
			MultiPath: []*netlink.NexthopInfo{{LinkIndex: 4}, {LinkIndex: 5}}},
	}
	route, exists, hooks, err := s.plan(1, addrs, routes)
	if err != nil || exists || route.Type != unix.RTN_UNICAST || route.LinkIndex != 1 ||
		route.Dst.String() != s.cidr.String() || route.Src.String() != s.nodeIP.String() || route.MTU != 1450 {
		t.Fatalf("unexpected Service route %+v (exists %t): %v", route, exists, err)
	}
	want := []serviceHook{{index: 1, parent: netlink.HANDLE_MIN_INGRESS, name: "misokube_svc_host", program: "tc_host_ingress"}}
	for _, index := range []int{2, 4, 5, 8} {
		want = append(want,
			serviceHook{index: index, parent: netlink.HANDLE_MIN_INGRESS, name: "misokube_svc_edge", program: "tc_edge_ingress"},
			serviceHook{index: index, parent: netlink.HANDLE_MIN_EGRESS, name: "misokube_svc_masq", program: "tc_edge_egress"},
		)
	}
	if !slices.Equal(hooks, want) {
		t.Fatalf("unexpected Service hooks: %+v", hooks)
	}
	if _, found, _, err := s.plan(1, addrs, append(routes, route)); err != nil || !found {
		t.Fatalf("existing route not recovered: %v", err)
	}
	if _, _, _, err := s.plan(1, nil, routes); err == nil {
		t.Fatal("accepted default gateway without local node address")
	}
}

func TestServiceHookPlanRejectsConflictingRoutes(t *testing.T) {
	s, addrs := serviceHookFixture()
	route, _, _, err := s.plan(1, addrs, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*netlink.Route){
		"wrong protocol": func(r *netlink.Route) { r.Protocol = unix.RTPROT_STATIC },
		"wrong metric":   func(r *netlink.Route) { r.Priority++ },
		"wrong source":   func(r *netlink.Route) { r.Src = net.IPv4(192, 0, 2, 2) },
		"wrong MTU":      func(r *netlink.Route) { r.MTU = 0 },
		"wrong device":   func(r *netlink.Route) { r.LinkIndex = 2 },
		"local":          func(r *netlink.Route) { r.Type, r.Table = unix.RTN_LOCAL, unix.RT_TABLE_LOCAL },
		"shadowing": func(r *netlink.Route) {
			r.Dst = &net.IPNet{IP: net.IPv4(10, 96, 0, 1), Mask: net.CIDRMask(32, 32)}
		},
	} {
		t.Run(name, func(t *testing.T) {
			conflict := route
			mutate(&conflict)
			if _, _, _, err := s.plan(1, addrs, []netlink.Route{conflict}); err == nil {
				t.Fatal("accepted a conflicting route")
			}
		})
	}
}

func TestServiceHookFilterOwnership(t *testing.T) {
	s, addrs := serviceHookFixture()
	_, _, hooks, err := s.plan(1, addrs, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, hook := range hooks {
		t.Run(hook.name, func(t *testing.T) { checkServiceFilterOwnership(t, hook) })
	}
}

func checkServiceFilterOwnership(t *testing.T, hook serviceHook) {
	own := hook.filter(4)
	if own.Parent != hook.parent || own.Priority != 19787 || own.Handle != 0x4d4b || own.Protocol != unix.ETH_P_IP {
		t.Fatalf("unexpected attachment parameters: %+v", own)
	}
	own.Id = 42
	other := &netlink.MatchAll{FilterAttrs: netlink.FilterAttrs{Priority: 1}}
	if id, err := hook.filterID([]netlink.Filter{other, own}); id != 42 || err != nil {
		t.Fatalf("current filter ID = %d, err = %v", id, err)
	}
	other.Priority = own.Priority
	for _, filter := range []netlink.Filter{other, own} {
		if _, err := hook.filterID([]netlink.Filter{own, filter}); err == nil {
			t.Fatal("accepted a second filter at the reserved priority")
		}
	}
	for _, mutate := range []func(*netlink.BpfFilter){
		func(f *netlink.BpfFilter) { f.Name = "foreign" },
		func(f *netlink.BpfFilter) { f.Handle++ },
		func(f *netlink.BpfFilter) { f.Parent = netlink.HANDLE_CLSACT },
		func(f *netlink.BpfFilter) { f.LinkIndex++ },
		func(f *netlink.BpfFilter) { f.DirectAction = false },
		func(f *netlink.BpfFilter) { f.Protocol = unix.ETH_P_ALL },
		func(f *netlink.BpfFilter) { f.Id = 0 },
	} {
		foreign := *own
		mutate(&foreign)
		if _, err := hook.filterID([]netlink.Filter{&foreign}); err == nil {
			t.Fatalf("accepted foreign filter %+v", foreign)
		}
	}
}

// Use a disposable network namespace for real filter IDs and route dumps.
// Pass-through programs let the test exercise replacement and conflicts
// independently of the Service maps or the packet translation code.
func TestIntegrationServiceHookRecovery(t *testing.T) {
	if os.Getenv("MISOKUBE_EBPF_INTEGRATION") != "1" {
		t.Skip("requires disposable loopback-only namespace")
	}
	links, err := net.Interfaces()
	if err != nil || len(links) != 1 || links[0].Name != "lo" {
		t.Fatal("requires a loopback-only network namespace")
	}
	s, addrs := serviceHookFixture()
	node := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "worker"}}
	if err := netlink.LinkAdd(node); err != nil {
		t.Fatal(err)
	}
	if err := netlink.AddrAdd(node, &addrs[0]); err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkSetUp(node); err != nil {
		t.Fatal(err)
	}
	programs := func() *ebpf.Collection {
		t.Helper()
		c := &ebpf.Collection{Programs: map[string]*ebpf.Program{}}
		t.Cleanup(c.Close)
		for _, name := range []string{"tc_host_ingress", "tc_edge_ingress", "tc_edge_egress"} {
			c.Programs[name], err = ebpf.NewProgram(&ebpf.ProgramSpec{Name: name, Type: ebpf.SchedCLS, License: "GPL",
				Instructions: asm.Instructions{asm.Mov.Imm(asm.R0, 0), asm.Return()}})
			if err != nil {
				t.Fatal(err)
			}
		}
		return c
	}
	var installed *ebpf.Collection
	for range 2 {
		s, _ = serviceHookFixture()
		installed = programs()
		if err := s.install(installed); err != nil {
			t.Fatal(err)
		}
		if err := CheckServiceHooks(); err != nil {
			t.Fatal(err)
		}
	}
	route, _, hooks, err := s.inspect()
	if err != nil {
		t.Fatal(err)
	}
	if err := netlink.RouteDel(&route); err != nil {
		t.Fatal(err)
	}
	if CheckServiceHooks() == nil {
		t.Fatal("lost route passed health check")
	}
	if err := netlink.RouteAdd(&route); err != nil {
		t.Fatal(err)
	}
	if len(hooks) != 3 {
		t.Fatalf("expected loopback ingress and both edge hooks: %+v", hooks)
	}
	for _, hook := range hooks[1:] {
		if err := netlink.FilterDel(hook.filter(-1)); err != nil {
			t.Fatal(err)
		}
		if CheckServiceHooks() == nil {
			t.Fatalf("missing %s passed health check", hook.name)
		}
		replacement := hook.filter(installed.Programs["tc_host_ingress"].FD())
		if err := netlink.FilterAdd(replacement); err != nil {
			t.Fatal(err)
		}
		if CheckServiceHooks() == nil {
			t.Fatalf("foreign replacement for %s passed health check", hook.name)
		}
		next, _ := serviceHookFixture()
		if err := next.install(programs()); err == nil {
			t.Fatalf("replaced a foreign program using filter name %s", hook.name)
		}
		if id, err := hook.currentID(); err != nil || id != hooks[0].id {
			t.Fatalf("conflict changed foreign filter %s: %d, %v", hook.name, id, err)
		}
		if err := netlink.FilterReplace(hook.filter(installed.Programs[hook.program].FD())); err != nil {
			t.Fatal(err)
		}
		// The conflicting filter must have stopped recovery before it
		// replaced any other ingress or egress program.
		if err := CheckServiceHooks(); err != nil {
			t.Fatal(err)
		}
	}
}
