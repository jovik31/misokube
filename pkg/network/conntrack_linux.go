package network

import (
	"fmt"
	"net"
	"net/netip"

	"github.com/vishvananda/netlink"
)

// PurgePodConnections removes host conntrack state associated with a retired
// address, including Pod addresses that appear only in the translated tuple.
func (n *Linux) PurgePodConnections(ip netip.Addr) error {
	address := net.IP(ip.AsSlice())
	filters := make([]netlink.CustomConntrackFilter, 0, 3)
	for _, field := range []netlink.ConntrackFilterType{
		netlink.ConntrackOrigSrcIP, netlink.ConntrackOrigDstIP, netlink.ConntrackReplyAnyIP,
	} {
		filter := &netlink.ConntrackFilter{}
		if err := filter.AddIP(field, address); err != nil {
			return fmt.Errorf("select connections for %s: %w", ip, err)
		}
		filters = append(filters, filter)
	}
	if _, err := netlink.ConntrackDeleteFilters(netlink.ConntrackTable, netlink.FAMILY_V4, filters...); err != nil {
		return fmt.Errorf("purge connections for %s: %w", ip, err)
	}
	return nil
}
