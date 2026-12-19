package ebpf

import (
	"net/netip"

	"github/misokube/pkg/ebpf/loader"
)

// ReplaceDNSBackends publishes the approved CoreDNS endpoint addresses to the
// Pod and VXLAN forwarding programs on this node.
func ReplaceDNSBackends(ips []netip.Addr) error {
	return loader.ReplaceDNSBackends(ips)
}
