package loader

import (
	"errors"
	"fmt"
	"net/netip"
	"sync"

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

// Reuse bounded buffers for repeated health probes. The mutex protects this
// scratch space, including the full read/diff/write cycle on reconciliation.
type peerWorkspace struct {
	mu      sync.Mutex
	keys    [128][4]byte
	macs    [128][6]byte
	changes peerChanges
}

// The caller holds peerWork.mu. Read the actual
// kernel entries even on a quiet node so an unexpected grant cannot hide
// behind a userspace cache. Batch lookup avoids two syscalls per peer.
func (fw *NodeRouter) scanPeerVTEPs(visit func([4]byte, [6]byte) error) error {
	if fw.peerVTEPs == nil {
		return errors.New("node router has no peer VTEP map")
	}
	var cursor ebpf.MapBatchCursor
	keys := fw.peerWork.keys[:]
	macs := fw.peerWork.macs[:]
	total := 0
	for {
		n, err := fw.peerVTEPs.BatchLookup(&cursor, keys, macs, nil)
		if total == 0 && errors.Is(err, ebpf.ErrNotSupported) {
			var key [4]byte
			var mac [6]byte
			entries := fw.peerVTEPs.Iterate()
			for entries.Next(&key, &mac) {
				if err := visit(key, mac); err != nil {
					return err
				}
			}
			return entries.Err()
		}
		// The last batch can contain entries and return ErrKeyNotExist.
		if err != nil && !errors.Is(err, ebpf.ErrKeyNotExist) {
			return fmt.Errorf("read peer VTEPs: %w", err)
		}
		total += n
		if n > len(keys) || total > peerVTEPsMaxEntries || (err == nil && n == 0) {
			return errors.New("invalid peer VTEP batch")
		}
		for i := range n {
			if err := visit(keys[i], macs[i]); err != nil {
				return err
			}
		}
		if err != nil {
			return nil
		}
	}
}

// CheckPeerVTEPs verifies both required identities and the absence of stale
// grants in the service-aware program's private map.
func (fw *NodeRouter) CheckPeerVTEPs(peers map[netip.Addr][6]byte) error {
	fw.peerWork.mu.Lock()
	defer fw.peerWork.mu.Unlock()
	count := 0
	err := fw.scanPeerVTEPs(func(key [4]byte, mac [6]byte) error {
		ip := netip.AddrFrom4(key)
		if want, ok := peers[ip]; !ok || want != mac {
			return fmt.Errorf("unexpected peer VTEP identity for %s", ip)
		}
		count++
		return nil
	})
	if err != nil {
		return err
	}
	if count != len(peers) {
		return fmt.Errorf("found %d peer VTEPs, want %d", count, len(peers))
	}
	return nil
}

type peerChanges struct {
	add    map[[4]byte][6]byte
	remove [][4]byte
}

func (c *peerChanges) reset(peers map[netip.Addr][6]byte) error {
	if len(peers) > peerVTEPsMaxEntries {
		return fmt.Errorf("too many peer VTEPs: %d", len(peers))
	}
	if c.add == nil {
		c.add = make(map[[4]byte][6]byte, len(peers))
	}
	clear(c.add)
	c.remove = c.remove[:0]
	for ip, mac := range peers {
		if !ip.Is4() || !ip.IsGlobalUnicast() {
			return fmt.Errorf("invalid peer VTEP address %s", ip)
		}
		c.add[ip.As4()] = mac
	}
	return nil
}

func (c *peerChanges) observe(key [4]byte, mac [6]byte) error {
	if desired, keep := c.add[key]; keep && desired == mac {
		delete(c.add, key)
	} else {
		// A replacement MAC also revokes the previous identity.
		c.remove = append(c.remove, key)
	}
	return nil
}

// ReplacePeerVTEPs reconciles the identities of hosts in the VXLAN underlay.
func (fw *NodeRouter) ReplacePeerVTEPs(peers map[netip.Addr][6]byte) error {
	if fw.peerVTEPs == nil {
		return nil
	}
	fw.peerWork.mu.Lock()
	defer fw.peerWork.mu.Unlock()
	changes := &fw.peerWork.changes
	if err := changes.reset(peers); err != nil {
		return err
	}
	if err := fw.scanPeerVTEPs(changes.observe); err != nil {
		return err
	}
	// Revoke all stale identities before granting any new ones. A failed
	// pass can be retried from the actual kernel map, even at capacity.
	for _, key := range changes.remove {
		if err := fw.peerVTEPs.Delete(key); err != nil && !errors.Is(err, ebpf.ErrKeyNotExist) {
			return fmt.Errorf("remove peer VTEP %s: %w", netip.AddrFrom4(key), err)
		}
	}
	for key, mac := range changes.add {
		if err := fw.peerVTEPs.Update(key, mac, ebpf.UpdateNoExist); err != nil {
			return fmt.Errorf("publish peer VTEP %s: %w", netip.AddrFrom4(key), err)
		}
	}
	return nil
}
