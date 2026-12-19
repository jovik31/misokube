package loader

import (
	"errors"
	"fmt"
	"net/netip"

	"github.com/cilium/ebpf"
)

const (
	peerVTEPsName       = "tc_peer_vteps"
	peerVTEPsMaxEntries = 4096
)

func newPeerVTEPsMap() (*ebpf.Map, error) {
	m, err := ebpf.NewMap(&ebpf.MapSpec{
		Name: peerVTEPsName, Type: ebpf.Hash, KeySize: 4, ValueSize: 6, MaxEntries: peerVTEPsMaxEntries,
	})
	if err != nil {
		return nil, fmt.Errorf("create peer VTEPs map: %w", err)
	}
	return m, nil
}

// ReplacePeerVTEPs reconciles the identities of hosts in the VXLAN underlay.
func (fw *NodeRouter) ReplacePeerVTEPs(peers map[netip.Addr][6]byte) error {
	if fw.peerVTEPs == nil {
		return nil
	}
	if len(peers) > peerVTEPsMaxEntries {
		return fmt.Errorf("too many peer VTEPs: %d", len(peers))
	}
	for ip := range peers {
		if !ip.Is4() || !ip.IsGlobalUnicast() {
			return fmt.Errorf("invalid peer VTEP address %s", ip)
		}
	}
	var stale [][4]byte
	var key [4]byte
	var mac [6]byte
	entries := fw.peerVTEPs.Iterate()
	for entries.Next(&key, &mac) {
		if desired, keep := peers[netip.AddrFrom4(key)]; !keep || desired != mac {
			stale = append(stale, key)
		}
	}
	if err := entries.Err(); err != nil {
		return err
	}
	for _, key := range stale {
		if err := fw.peerVTEPs.Delete(key); err != nil && !errors.Is(err, ebpf.ErrKeyNotExist) {
			return err
		}
	}
	for ip, mac := range peers {
		if err := fw.peerVTEPs.Update(ip.As4(), mac, ebpf.UpdateAny); err != nil {
			return err
		}
	}
	return nil
}
