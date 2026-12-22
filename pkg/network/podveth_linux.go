//go:build linux

package network

import (
	"errors"
	"fmt"
	"net"
	"net/netip"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

var (
	// ErrPodVethNotFound means the kernel no longer has the local /32 route and
	// veth that MIsoKube created for the Pod.
	ErrPodVethNotFound = errors.New("network: Pod veth not found")

	linkByIndex = netlink.LinkByIndex
)

// FindPodVeth rediscovers the host side of an existing local Pod veth from the
// /32 route installed by SetupVeth.
//
// MIsoKube deliberately does not persist the host-veth name or ifindex. Both are
// kernel-runtime state and can be recovered from the route:
//
//	podIP/32 -> host veth ifindex -> host veth name
//
// Only a directly connected, link-scope /32 route in the main table that
// points to a veth is accepted. A default route or a remote-node route must
// never be mistaken for a local Pod veth.
func (n *Linux) FindPodVeth(podIP netip.Addr) (Veth, error) {
	return n.findPodVeth(podIP, true)
}

// InspectPodVeth is read-only. An absent /32 is insufficient evidence of
// teardown if a surviving managed veth has lost its identifying route.
func (n *Linux) InspectPodVeth(podIP netip.Addr) (Veth, error) {
	return n.findPodVeth(podIP, false)
}

func (n *Linux) findPodVeth(podIP netip.Addr, restore bool) (Veth, error) {
	podIP = podIP.Unmap()
	if !podIP.IsValid() || !podIP.Is4() || podIP.Zone() != "" {
		return Veth{}, fmt.Errorf(
			"network: invalid IPv4 Pod address %s",
			podIP,
		)
	}

	routes, err := routeListFiltered(
		netlink.FAMILY_V4,
		&netlink.Route{Table: unix.RT_TABLE_MAIN},
		netlink.RT_FILTER_TABLE,
	)
	if err != nil {
		return Veth{}, fmt.Errorf(
			"network: list main-table IPv4 routes for Pod %s: %w",
			podIP,
			err,
		)
	}

	var route *netlink.Route
	for i := range routes {
		if !isLocalPodHostRoute(routes[i], podIP) {
			if !restore {
				if dst, ok := prefixFromIPNet(routes[i].Dst); ok && dst == netip.PrefixFrom(podIP, 32) {
					return Veth{}, fmt.Errorf("network: unexpected /32 route for %s", podIP)
				}
			}
			continue
		}

		if route != nil {
			return Veth{}, fmt.Errorf(
				"network: multiple local /32 routes found for Pod %s",
				podIP,
			)
		}

		copy := routes[i]
		route = &copy
	}

	if !restore {
		if err := n.checkCleanupRoutes(routes, route); err != nil {
			return Veth{}, fmt.Errorf("network: quarantine Pod %s: %w", podIP, err)
		}
	}
	if route == nil {
		return Veth{}, fmt.Errorf(
			"%w: no local /32 route for %s",
			ErrPodVethNotFound,
			podIP,
		)
	}

	unresolved := ErrPodVethNotFound
	if !restore {
		unresolved = errors.New("network: ambiguous Pod veth")
	}
	link, err := linkByIndex(route.LinkIndex)
	if err != nil {
		if linkMissing(err) {
			return Veth{}, fmt.Errorf(
				"%w: route for %s points to missing ifindex %d",
				unresolved,
				podIP,
				route.LinkIndex,
			)
		}

		return Veth{}, fmt.Errorf(
			"network: lookup ifindex %d for Pod %s: %w",
			route.LinkIndex,
			podIP,
			err,
		)
	}

	if link == nil || link.Attrs() == nil {
		return Veth{}, fmt.Errorf(
			"%w: route for %s points to invalid ifindex %d",
			unresolved,
			podIP,
			route.LinkIndex,
		)
	}

	if link.Type() != "veth" {
		return Veth{}, fmt.Errorf(
			"%w: route for %s points to %q interface %q",
			unresolved,
			podIP,
			link.Type(),
			link.Attrs().Name,
		)
	}

	if link.Attrs().Index != route.LinkIndex || link.Attrs().Name == "" {
		return Veth{}, fmt.Errorf(
			"%w: veth for %s has invalid kernel identity",
			unresolved,
			podIP,
		)
	}

	if restore {
		if err := n.markPodInterface(link); err != nil {
			return Veth{}, err
		}
	} else if n.podInterfaceGroup != 0 && link.Attrs().Group != n.podInterfaceGroup {
		return Veth{}, fmt.Errorf("network: unexpected interface group for %s", podIP)
	}

	return Veth{
		HostName:    link.Attrs().Name,
		HostIfIndex: link.Attrs().Index,
	}, nil
}

// SetupVeth marks the host end before configuring the Pod, then installs one
// direct /32 per veth. During orphan cleanup the configurator excludes ADD
// and DEL. Verify this correspondence without relying on process-local state
// that would disappear across a daemon restart.
func (n *Linux) checkCleanupRoutes(routes []netlink.Route, target *netlink.Route) error {
	byLink := make(map[int]netip.Addr)
	byIP := make(map[netip.Addr]int)
	for _, route := range routes {
		dst, ok := prefixFromIPNet(route.Dst)
		if !ok || !isLocalPodHostRoute(route, dst.Addr()) {
			continue
		}
		byIP[dst.Addr()]++
		if _, exists := byLink[route.LinkIndex]; exists {
			byLink[route.LinkIndex] = netip.Addr{}
		} else {
			byLink[route.LinkIndex] = dst.Addr()
		}
	}
	if target != nil {
		if !byLink[target.LinkIndex].IsValid() {
			return fmt.Errorf("ifindex %d has multiple Pod routes", target.LinkIndex)
		}
		return nil
	}
	if n.podInterfaceGroup == 0 {
		return errors.New("cannot identify managed veths without an interface group")
	}
	links, err := linkListAll()
	if err != nil {
		return fmt.Errorf("list managed veths: %w", err)
	}
	if len(links) == 0 {
		return errors.New("empty link inventory")
	}
	for _, link := range links {
		if link == nil || link.Attrs() == nil {
			return errors.New("incomplete link inventory")
		}
		attrs := link.Attrs()
		if attrs.Group != n.podInterfaceGroup {
			continue
		}
		if link.Type() != "veth" || byIP[byLink[attrs.Index]] != 1 {
			return fmt.Errorf("managed interface %q has no unique Pod route", attrs.Name)
		}
	}
	return nil
}

// DisablePodVeth revokes a recovered veth without releasing or deleting it.
func (n *Linux) DisablePodVeth(veth Veth) error {
	link, err := findPodVethLink(veth)
	if err != nil || link == nil {
		return err
	}
	return linkSetDown(link)
}

// RemovePodVeth takes the host link down before deleting the pair so a failed
// deletion can leave the link disabled. The sandbox namespace need not exist.
func (n *Linux) RemovePodVeth(veth Veth) error {
	link, err := findPodVethLink(veth)
	if err != nil || link == nil {
		return err
	}
	return removeVethLink(link)
}

func findPodVethLink(veth Veth) (netlink.Link, error) {
	link, err := linkByName(veth.HostName)
	if linkMissing(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if link.Type() != "veth" || link.Attrs().Index != veth.HostIfIndex {
		return nil, fmt.Errorf("pod veth %q changed since discovery", veth.HostName)
	}
	return link, nil
}

func isLocalPodHostRoute(
	route netlink.Route,
	podIP netip.Addr,
) bool {
	if route.Dst == nil ||
		route.LinkIndex <= 0 ||
		route.Scope != netlink.SCOPE_LINK ||
		len(route.Gw) != 0 {
		return false
	}

	prefix, ok := prefixFromIPNet(route.Dst)
	if !ok {
		return false
	}

	return prefix.Bits() == 32 &&
		prefix.Addr() == podIP
}

func prefixFromIPNet(network *net.IPNet) (netip.Prefix, bool) {
	if network == nil || network.IP == nil {
		return netip.Prefix{}, false
	}

	ones, bits := network.Mask.Size()
	if ones < 0 || bits != 32 {
		return netip.Prefix{}, false
	}

	addr, ok := netip.AddrFromSlice(network.IP)
	if !ok {
		return netip.Prefix{}, false
	}
	addr = addr.Unmap()
	if !addr.Is4() {
		return netip.Prefix{}, false
	}

	return netip.PrefixFrom(addr, ones).Masked(), true
}
