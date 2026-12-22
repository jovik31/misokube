//go:build linux

package network

import (
	"errors"
	"net/netip"
	"syscall"
	"testing"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

func TestRemovePodVethDisablesLinkBeforeAttemptingDeletion(t *testing.T) {
	hooks := saveNetworkHooks()
	defer restoreNetworkHooks(hooks)

	veth := Veth{HostName: "veth-pod", HostIfIndex: 42}
	hostLink := &netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: veth.HostName, Index: veth.HostIfIndex}}
	linkByName = func(name string) (netlink.Link, error) {
		if name != veth.HostName {
			t.Fatalf("looked up %q, want %q", name, veth.HostName)
		}
		return hostLink, nil
	}
	disabled := false
	linkSetDown = func(link netlink.Link) error {
		disabled = link == hostLink
		return nil
	}
	deleteErr := errors.New("link deletion failed")
	linkDelete = func(link netlink.Link) error {
		if !disabled || link != hostLink {
			t.Fatal("wrong link or deletion ran before disabling the veth")
		}
		return deleteErr
	}

	if err := NewLinux().RemovePodVeth(veth); !errors.Is(err, deleteErr) {
		t.Fatalf("got %v, want wrapped deletion error", err)
	}
}

func TestFindPodVeth(t *testing.T) {
	t.Run("unconfigured group", func(t *testing.T) { testFindPodVeth(t, 0, 0, nil) })
	t.Run("configured group", func(t *testing.T) { testFindPodVeth(t, 100, 0, nil) })
	t.Run("already configured", func(t *testing.T) { testFindPodVeth(t, 100, 100, nil) })
	t.Run("group update failed", func(t *testing.T) {
		testFindPodVeth(t, 100, 0, errors.New("link group update failed"))
	})
}

func testFindPodVeth(t *testing.T, group, existingGroup uint32, groupErr error) {
	t.Helper()
	oldRoutes := routeListFiltered
	oldLink := linkByIndex
	oldGroup := linkSetGroup
	defer func() {
		routeListFiltered = oldRoutes
		linkByIndex = oldLink
		linkSetGroup = oldGroup
	}()

	podIP := netip.MustParseAddr("10.244.1.10")

	routeListFiltered = func(
		family int,
		filter *netlink.Route,
		mask uint64,
	) ([]netlink.Route, error) {
		if family != netlink.FAMILY_V4 {
			t.Fatalf("family = %d, want FAMILY_V4", family)
		}
		if filter == nil || filter.Table != unix.RT_TABLE_MAIN {
			t.Fatalf("route filter = %+v, want main table", filter)
		}
		if mask != netlink.RT_FILTER_TABLE {
			t.Fatalf("filter mask = %#x, want RT_FILTER_TABLE", mask)
		}

		return []netlink.Route{
			{
				Dst:       prefixToIPNet(netip.MustParsePrefix("10.244.0.0/16")),
				LinkIndex: 9,
				Scope:     netlink.SCOPE_LINK,
				Table:     unix.RT_TABLE_MAIN,
			},
			{
				Dst:       prefixToIPNet(netip.PrefixFrom(podIP, 32)),
				LinkIndex: 42,
				Scope:     netlink.SCOPE_LINK,
				Table:     unix.RT_TABLE_MAIN,
			},
		}, nil
	}

	linkByIndex = func(index int) (netlink.Link, error) {
		if index != 42 {
			t.Fatalf("ifindex = %d, want 42", index)
		}
		return &netlink.Veth{
			LinkAttrs: netlink.LinkAttrs{
				Name:  "veth-host",
				Index: 42,
				Group: existingGroup,
			},
		}, nil
	}

	groupSet := false
	linkSetGroup = func(link netlink.Link, got int) error {
		if group == 0 || group == existingGroup || groupSet || link.Attrs().Index != 42 || got != int(group) {
			t.Fatalf("unexpected host group update: ifindex %d, group %d", link.Attrs().Index, got)
		}
		groupSet = true
		return groupErr
	}

	network := NewLinux()
	network.SetPodInterfaceGroup(group)
	_, inspectErr := network.InspectPodVeth(podIP)
	if groupSet || (inspectErr != nil) != (group != 0 && group != existingGroup) || errors.Is(inspectErr, ErrPodVethNotFound) {
		t.Fatalf("cleanup inspection changed group or misidentified the link: groupSet=%t err=%v", groupSet, inspectErr)
	}
	got, err := network.FindPodVeth(podIP)
	if group != 0 && group != existingGroup && !groupSet {
		t.Fatal("recovered host veth was not marked")
	}
	if groupErr != nil {
		if !errors.Is(err, groupErr) {
			t.Fatalf("error = %v, want wrapped %v", err, groupErr)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}

	if got.HostName != "veth-host" {
		t.Fatalf("host name = %q, want veth-host", got.HostName)
	}
	if got.HostIfIndex != 42 {
		t.Fatalf("host ifindex = %d, want 42", got.HostIfIndex)
	}
}

func TestFindPodVethRejectsDefaultOrRemoteRoute(t *testing.T) {
	oldRoutes := routeListFiltered
	defer func() { routeListFiltered = oldRoutes }()

	podIP := netip.MustParseAddr("10.244.2.10")

	routeListFiltered = func(
		int,
		*netlink.Route,
		uint64,
	) ([]netlink.Route, error) {
		return []netlink.Route{
			{
				Dst:       prefixToIPNet(netip.MustParsePrefix("10.244.0.0/16")),
				LinkIndex: 2,
				Scope:     netlink.SCOPE_LINK,
				Table:     unix.RT_TABLE_MAIN,
			},
			{
				Dst:       prefixToIPNet(netip.PrefixFrom(podIP, 32)),
				LinkIndex: 8,
				Gw:        addrToNetIP(netip.MustParseAddr("192.0.2.2")),
				Scope:     netlink.SCOPE_UNIVERSE,
				Table:     unix.RT_TABLE_MAIN,
			},
		}, nil
	}

	_, err := NewLinux().FindPodVeth(podIP)
	if !errors.Is(err, ErrPodVethNotFound) {
		t.Fatalf("error = %v, want ErrPodVethNotFound", err)
	}
}

func TestFindPodVethRejectsNonVethInterface(t *testing.T) {
	oldRoutes := routeListFiltered
	oldLink := linkByIndex
	defer func() {
		routeListFiltered = oldRoutes
		linkByIndex = oldLink
	}()

	podIP := netip.MustParseAddr("10.244.1.10")

	routeListFiltered = func(
		int,
		*netlink.Route,
		uint64,
	) ([]netlink.Route, error) {
		return []netlink.Route{{
			Dst:       prefixToIPNet(netip.PrefixFrom(podIP, 32)),
			LinkIndex: 42,
			Scope:     netlink.SCOPE_LINK,
			Table:     unix.RT_TABLE_MAIN,
		}}, nil
	}

	linkByIndex = func(int) (netlink.Link, error) {
		return &netlink.Dummy{
			LinkAttrs: netlink.LinkAttrs{
				Name:  "dummy0",
				Index: 42,
			},
		}, nil
	}

	_, err := NewLinux().FindPodVeth(podIP)
	if !errors.Is(err, ErrPodVethNotFound) {
		t.Fatalf("error = %v, want ErrPodVethNotFound", err)
	}
	if _, err := NewLinux().InspectPodVeth(podIP); err == nil || errors.Is(err, ErrPodVethNotFound) {
		t.Fatalf("cleanup treated a non-veth route as absent: %v", err)
	}
}

func TestFindPodVethMissingInterface(t *testing.T) {
	oldRoutes := routeListFiltered
	oldLink := linkByIndex
	defer func() {
		routeListFiltered = oldRoutes
		linkByIndex = oldLink
	}()

	podIP := netip.MustParseAddr("10.244.1.10")

	routeListFiltered = func(
		int,
		*netlink.Route,
		uint64,
	) ([]netlink.Route, error) {
		return []netlink.Route{{
			Dst:       prefixToIPNet(netip.PrefixFrom(podIP, 32)),
			LinkIndex: 42,
			Scope:     netlink.SCOPE_LINK,
			Table:     unix.RT_TABLE_MAIN,
		}}, nil
	}

	linkByIndex = func(int) (netlink.Link, error) {
		return nil, syscall.ENODEV
	}

	_, err := NewLinux().FindPodVeth(podIP)
	if !errors.Is(err, ErrPodVethNotFound) {
		t.Fatalf("error = %v, want ErrPodVethNotFound", err)
	}
}

func TestFindPodVethRejectsAmbiguousRoutes(t *testing.T) {
	oldRoutes := routeListFiltered
	defer func() { routeListFiltered = oldRoutes }()

	podIP := netip.MustParseAddr("10.244.1.10")
	route := netlink.Route{
		Dst:       prefixToIPNet(netip.PrefixFrom(podIP, 32)),
		LinkIndex: 42,
		Scope:     netlink.SCOPE_LINK,
		Table:     unix.RT_TABLE_MAIN,
	}

	routeListFiltered = func(
		int,
		*netlink.Route,
		uint64,
	) ([]netlink.Route, error) {
		return []netlink.Route{route, route}, nil
	}

	if _, err := NewLinux().FindPodVeth(podIP); err == nil {
		t.Fatal("expected ambiguous-route error")
	}
}

func TestFindPodVethWrapsRouteListError(t *testing.T) {
	oldRoutes := routeListFiltered
	defer func() { routeListFiltered = oldRoutes }()

	wantErr := errors.New("route list failed")
	routeListFiltered = func(
		int,
		*netlink.Route,
		uint64,
	) ([]netlink.Route, error) {
		return nil, wantErr
	}

	_, err := NewLinux().FindPodVeth(
		netip.MustParseAddr("10.244.1.10"),
	)
	if !errors.Is(err, wantErr) {
		t.Fatalf("error = %v, want wrapped %v", err, wantErr)
	}
}

func TestInspectPodVethRequiresUniqueHostRoutes(t *testing.T) {
	oldRoutes, oldLinks := routeListFiltered, linkListAll
	t.Cleanup(func() { routeListFiltered, linkListAll = oldRoutes, oldLinks })
	n := NewLinux()
	n.SetPodInterfaceGroup(100)
	target := netip.MustParseAddr("10.244.1.10")
	managed := &netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: "veth-managed", Index: 42, Group: 100}}
	unmanaged := &netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: "eth0", Index: 2}}
	other := netlink.Route{
		LinkIndex: 42, Scope: netlink.SCOPE_LINK,
		Dst: prefixToIPNet(netip.MustParsePrefix("10.244.1.11/32")),
	}
	second := other
	second.Dst = prefixToIPNet(netip.PrefixFrom(target, 32))
	remote := other
	remote.Scope = netlink.SCOPE_UNIVERSE
	remote.Gw = addrToNetIP(netip.MustParseAddr("192.0.2.2"))
	duplicate := other
	duplicate.LinkIndex = 43
	for _, tc := range []struct {
		name    string
		links   []netlink.Link
		routes  []netlink.Route
		linkErr error
		absent  bool
	}{
		{name: "lost route", links: []netlink.Link{managed}},
		{name: "remote route", links: []netlink.Link{managed}, routes: []netlink.Route{remote}},
		{name: "shared interface", links: []netlink.Link{managed}, routes: []netlink.Route{other, second}},
		{name: "ambiguous other address", links: []netlink.Link{managed}, routes: []netlink.Route{other, duplicate}},
		{name: "empty inventory"},
		{name: "failed listing", linkErr: syscall.EIO},
		{name: "unrelated veth", links: []netlink.Link{unmanaged}, absent: true},
		{name: "other managed veth accounted for", links: []netlink.Link{managed, unmanaged}, routes: []netlink.Route{other}, absent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			routeListFiltered = func(int, *netlink.Route, uint64) ([]netlink.Route, error) { return tc.routes, nil }
			linkListAll = func() ([]netlink.Link, error) { return tc.links, tc.linkErr }
			_, err := n.InspectPodVeth(target)
			if err == nil || errors.Is(err, ErrPodVethNotFound) != tc.absent {
				t.Fatalf("want confirmed absence %t, got %v", tc.absent, err)
			}
		})
	}
}
