//go:build linux

package network

import (
	"errors"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/vishvananda/netlink"
)

type fakeNetNS struct{}

func (fakeNetNS) Do(fn func(ns.NetNS) error) error {
	return fn(fakeNetNS{})
}

func (fakeNetNS) Set() error   { return nil }
func (fakeNetNS) Path() string { return "/fake/netns" }
func (fakeNetNS) Fd() uintptr  { return 0 }
func (fakeNetNS) Close() error { return nil }

type networkHooks struct {
	getNS         func(string) (ns.NetNS, error)
	setupVethPair func(string, int, ns.NetNS) (string, string, error)
	linkByName    func(string) (netlink.Link, error)
	addrAdd       func(netlink.Link, *netlink.Addr) error
	addrReplace   func(netlink.Link, *netlink.Addr) error
	addrList      func(netlink.Link, int) ([]netlink.Addr, error)
	linkSetGroup  func(netlink.Link, int) error
	linkSetMTU    func(netlink.Link, int) error
	linkSetUp     func(netlink.Link) error
	linkSetDown   func(netlink.Link) error
	linkDelete    func(netlink.Link) error
	routeReplace  func(*netlink.Route) error
	neighborSet   func(*netlink.Neigh) error
	disableTSO    func(string) error
}

func saveNetworkHooks() networkHooks {
	return networkHooks{
		getNS:         getNS,
		setupVethPair: setupVethPair,
		linkByName:    linkByName,
		addrAdd:       addrAdd,
		addrReplace:   addrReplace,
		addrList:      addrList,
		linkSetGroup:  linkSetGroup,
		linkSetMTU:    linkSetMTU,
		linkSetUp:     linkSetUp,
		linkSetDown:   linkSetDown,
		linkDelete:    linkDelete,
		routeReplace:  routeReplace,
		neighborSet:   neighborSet,
		disableTSO:    disableTSO,
	}
}

func restoreNetworkHooks(h networkHooks) {
	getNS = h.getNS
	setupVethPair = h.setupVethPair
	linkByName = h.linkByName
	addrAdd = h.addrAdd
	addrReplace = h.addrReplace
	addrList = h.addrList
	linkSetGroup = h.linkSetGroup
	linkSetMTU = h.linkSetMTU
	linkSetUp = h.linkSetUp
	linkSetDown = h.linkSetDown
	linkDelete = h.linkDelete
	routeReplace = h.routeReplace
	neighborSet = h.neighborSet
	disableTSO = h.disableTSO
}

func TestSetupVethValidation(t *testing.T) {
	network := NewLinux()
	podIP := netip.MustParseAddr("10.244.0.10")
	gateway := netip.MustParseAddr("169.254.1.1")

	tests := []struct {
		name      string
		netnsPath string
		ifName    string
		podIP     netip.Addr
		gateway   netip.Addr
		mtu       int
	}{
		{name: "empty netns", ifName: "eth0", podIP: podIP, gateway: gateway, mtu: 1500},
		{name: "empty interface", netnsPath: "/netns", podIP: podIP, gateway: gateway, mtu: 1500},
		{name: "long interface", netnsPath: "/netns", ifName: "this-interface-is-too-long", podIP: podIP, gateway: gateway, mtu: 1500},
		{name: "invalid pod address", netnsPath: "/netns", ifName: "eth0", gateway: gateway, mtu: 1500},
		{name: "ipv6 pod address", netnsPath: "/netns", ifName: "eth0", podIP: netip.MustParseAddr("fd00::10"), gateway: gateway, mtu: 1500},
		{name: "invalid gateway", netnsPath: "/netns", ifName: "eth0", podIP: podIP, mtu: 1500},
		{name: "ipv6 gateway", netnsPath: "/netns", ifName: "eth0", podIP: podIP, gateway: netip.MustParseAddr("fd00::1"), mtu: 1500},
		{name: "invalid mtu", netnsPath: "/netns", ifName: "eth0", podIP: podIP, gateway: gateway},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := network.SetupVeth(
				tt.netnsPath,
				tt.ifName,
				tt.podIP,
				tt.gateway,
				tt.mtu,
			)
			if err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}

func TestSetupVethReturnsHostIfIndex(t *testing.T) {
	t.Run("unconfigured group", func(t *testing.T) { testSetupVeth(t, 0) })
	t.Run("configured group", func(t *testing.T) { testSetupVeth(t, 100) })
}

func testSetupVeth(t *testing.T, group uint32) {
	t.Helper()
	hooks := saveNetworkHooks()
	defer restoreNetworkHooks(hooks)

	getNS = func(string) (ns.NetNS, error) {
		return fakeNetNS{}, nil
	}
	setupVethPair = func(string, int, ns.NetNS) (string, string, error) {
		return "veth-host", "eth0", nil
	}

	containerLink := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{
		Name:  "eth0",
		Index: 11,
	}}
	hostLink := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{
		Name:         "veth-host",
		Index:        42,
		HardwareAddr: net.HardwareAddr{0x02, 0x00, 0x00, 0x00, 0x00, 0x01},
	}}

	linkByName = func(name string) (netlink.Link, error) {
		switch name {
		case "eth0":
			return containerLink, nil
		case "veth-host":
			return hostLink, nil
		default:
			return nil, syscall.ENOENT
		}
	}

	marked := false
	linkSetGroup = func(link netlink.Link, got int) error {
		if group == 0 || marked || link != hostLink || got != int(group) {
			t.Fatalf("unexpected host group update: %s, %d", link.Attrs().Name, got)
		}
		marked = true
		return nil
	}

	var podAddress string
	addrAdd = func(_ netlink.Link, addr *netlink.Addr) error {
		if group != 0 && !marked {
			t.Fatal("Pod IP configured before host veth classification")
		}
		podAddress = addr.IPNet.String()
		return nil
	}

	addrReplace = func(_ netlink.Link, _ *netlink.Addr) error {
		t.Fatal("host veth must not receive an IPv4 address")
		return nil
	}

	linkSetMTU = func(netlink.Link, int) error { return nil }
	linkSetUp = func(netlink.Link) error { return nil }

	var tsoDisabledOn []string
	disableTSO = func(name string) error {
		tsoDisabledOn = append(tsoDisabledOn, name)
		return nil
	}

	var routes []netlink.Route
	routeReplace = func(route *netlink.Route) error {
		routes = append(routes, *route)
		return nil
	}

	neighborCalled := false
	neighborSet = func(neigh *netlink.Neigh) error {
		neighborCalled = true
		if neigh.LinkIndex != 11 {
			t.Fatalf("neighbor ifindex = %d, want 11", neigh.LinkIndex)
		}
		if got := neigh.IP.String(); got != "169.254.1.1" {
			t.Fatalf("neighbor IP = %s, want 169.254.1.1", got)
		}
		return nil
	}

	linkDelete = func(netlink.Link) error {
		t.Fatal("unexpected cleanup")
		return nil
	}

	network := NewLinux()
	network.SetPodInterfaceGroup(group)
	got, err := network.SetupVeth(
		"/fake/netns",
		"eth0",
		netip.MustParseAddr("10.244.0.10"),
		netip.MustParseAddr("169.254.1.1"),
		1450,
	)
	if err != nil {
		t.Fatal(err)
	}

	if got.HostName != "veth-host" {
		t.Fatalf("host name = %q, want %q", got.HostName, "veth-host")
	}
	if got.HostIfIndex != 42 {
		t.Fatalf("host ifindex = %d, want 42", got.HostIfIndex)
	}
	if podAddress != "10.244.0.10/32" {
		t.Fatalf("pod address = %s, want 10.244.0.10/32", podAddress)
	}
	if len(routes) != 3 {
		t.Fatalf("route count = %d, want 3", len(routes))
	}
	if !neighborCalled {
		t.Fatal("static gateway neighbor was not configured")
	}
	if len(tsoDisabledOn) != 0 {
		t.Fatalf("TSO unexpectedly disabled on %v", tsoDisabledOn)
	}
}

func TestSetupVethCleansUpPartialVeth(t *testing.T) {
	t.Run("Pod address", func(t *testing.T) { testSetupVethCleanup(t, 0, nil) })
	t.Run("host group", func(t *testing.T) { testSetupVethCleanup(t, 100, nil) })
	t.Run("cleanup failed", func(t *testing.T) {
		testSetupVethCleanup(t, 0, errors.New("link deletion failed"))
	})
}

func testSetupVethCleanup(t *testing.T, group uint32, deleteErr error) {
	t.Helper()
	hooks := saveNetworkHooks()
	defer restoreNetworkHooks(hooks)

	getNS = func(string) (ns.NetNS, error) {
		return fakeNetNS{}, nil
	}
	setupVethPair = func(string, int, ns.NetNS) (string, string, error) {
		return "veth-host", "eth0", nil
	}

	containerLink := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "eth0", Index: 11}}
	hostLink := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "veth-host", Index: 42}}

	linkByName = func(name string) (netlink.Link, error) {
		switch name {
		case "eth0":
			return containerLink, nil
		case "veth-host":
			return hostLink, nil
		default:
			return nil, syscall.ENOENT
		}
	}

	setupErr := errors.New("veth setup failed")
	addrAdd = func(netlink.Link, *netlink.Addr) error {
		if group != 0 {
			t.Fatal("Pod IP configuration ran after host group update failed")
		}
		return setupErr
	}
	linkSetGroup = func(link netlink.Link, got int) error {
		if group == 0 || link != hostLink || got != int(group) {
			t.Fatalf("unexpected host group update: %s, %d", link.Attrs().Name, got)
		}
		return setupErr
	}

	disabled := false
	linkSetDown = func(link netlink.Link) error {
		disabled = link == hostLink
		return nil
	}
	deleteAttempted := false
	linkDelete = func(link netlink.Link) error {
		if !disabled {
			t.Fatal("deletion ran before disabling the partial veth")
		}
		deleteAttempted = link == hostLink
		return deleteErr
	}

	network := NewLinux()
	network.SetPodInterfaceGroup(group)
	_, err := network.SetupVeth(
		"/fake/netns",
		"eth0",
		netip.MustParseAddr("10.244.0.10"),
		netip.MustParseAddr("169.254.1.1"),
		1450,
	)
	if !errors.Is(err, setupErr) {
		t.Fatalf("got %v, want wrapped setup error", err)
	}
	if !deleteAttempted {
		t.Fatal("partial host veth deletion was not attempted")
	}
	if incomplete := errors.Is(err, ErrVethCleanupIncomplete); incomplete != (deleteErr != nil) {
		t.Fatalf("unexpected cleanup status for delete error %v: %v", deleteErr, err)
	}
	if deleteErr != nil && !errors.Is(err, deleteErr) {
		t.Fatalf("got %v, want wrapped deletion error", err)
	}
}

func TestDeleteVethMissingNamespaceIsIdempotent(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing-netns")

	if err := NewLinux().DeleteVeth(missing, "eth0"); err != nil {
		t.Fatalf("delete missing namespace: %v", err)
	}
}

func TestDeleteVeth(t *testing.T) {
	hooks := saveNetworkHooks()
	defer restoreNetworkHooks(hooks)

	netnsPath := filepath.Join(t.TempDir(), "netns")
	if err := os.WriteFile(netnsPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	getNS = func(string) (ns.NetNS, error) {
		return fakeNetNS{}, nil
	}
	linkByName = func(name string) (netlink.Link, error) {
		return &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name}}, nil
	}

	deleted := false
	linkSetDown = func(netlink.Link) error { return nil }
	linkDelete = func(netlink.Link) error {
		deleted = true
		return nil
	}

	if err := NewLinux().DeleteVeth(netnsPath, "eth0"); err != nil {
		t.Fatal(err)
	}
	if !deleted {
		t.Fatal("veth was not deleted")
	}
}

func TestCheckVeth(t *testing.T) {
	hooks := saveNetworkHooks()
	defer restoreNetworkHooks(hooks)

	getNS = func(string) (ns.NetNS, error) {
		return fakeNetNS{}, nil
	}
	linkByName = func(name string) (netlink.Link, error) {
		return &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name}}, nil
	}
	addrList = func(netlink.Link, int) ([]netlink.Addr, error) {
		_, ipNet, err := net.ParseCIDR("10.244.0.10/32")
		if err != nil {
			t.Fatal(err)
		}
		ipNet.IP = net.ParseIP("10.244.0.10")
		return []netlink.Addr{{IPNet: ipNet}}, nil
	}

	if err := NewLinux().CheckVeth(
		"/fake/netns",
		"eth0",
		netip.MustParseAddr("10.244.0.10"),
	); err != nil {
		t.Fatal(err)
	}
}
