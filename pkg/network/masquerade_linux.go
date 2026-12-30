//go:build linux

package network

import (
	"fmt"
	"net/netip"

	"github.com/coreos/go-iptables/iptables"
)

type masqueradeRules interface {
	AppendUnique(table, chain string, rulespec ...string) error
	DeleteIfExists(table, chain string, rulespec ...string) error
}

var newIPv4IPTables = func() (masqueradeRules, error) {
	return iptables.NewWithProtocol(iptables.ProtocolIPv4)
}

// EnsureIPv4Masquerade ensures IPv4 traffic sourced from the cluster-wide Pod
// CIDR is masqueraded when it leaves that CIDR. Using a node-local PodCIDR
// would incorrectly SNAT cross-node Pod traffic.
func (n *Linux) EnsureIPv4Masquerade(clusterPodCIDR netip.Prefix) error {
	return updateIPv4Masquerade(clusterPodCIDR, "ensure", masqueradeRules.AppendUnique)
}

// RemoveIPv4Masquerade retires only the tagged rule for this cluster's Pod
// CIDR when upgrading to native egress. A missing rule is already retired.
func (n *Linux) RemoveIPv4Masquerade(clusterPodCIDR netip.Prefix) error {
	return updateIPv4Masquerade(clusterPodCIDR, "remove", masqueradeRules.DeleteIfExists)
}

func updateIPv4Masquerade(clusterPodCIDR netip.Prefix, action string,
	update func(masqueradeRules, string, string, ...string) error,
) error {
	if !clusterPodCIDR.IsValid() || !clusterPodCIDR.Addr().Is4() {
		return fmt.Errorf("%s IPv4 masquerade: invalid cluster Pod CIDR %s", action, clusterPodCIDR)
	}
	ipt, err := newIPv4IPTables()
	if err != nil {
		return fmt.Errorf("%s IPv4 masquerade: create iptables handle: %w", action, err)
	}

	cidr := clusterPodCIDR.Masked().String()
	if err := update(ipt, "nat", "POSTROUTING",
		"-s", cidr,
		"!", "-d", cidr,
		"-m", "comment", "--comment", "misokube-pod-egress",
		"-j", "MASQUERADE",
	); err != nil {
		return fmt.Errorf("%s IPv4 masquerade for %s: %w", action, cidr, err)
	}
	return nil
}
