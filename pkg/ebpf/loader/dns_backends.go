package loader

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"os"

	"github.com/cilium/ebpf"
)

const (
	tcDNSBackendsName       = "tc_dns_backends"
	tcDNSBackendsPath       = tcPinRoot + "/" + tcDNSBackendsName
	tcDNSBackendsMaxEntries = 4096
)

func dnsBackendsMapSpec() *ebpf.MapSpec {
	return &ebpf.MapSpec{
		Name:       tcDNSBackendsName,
		Type:       ebpf.Hash,
		KeySize:    4,
		ValueSize:  1,
		MaxEntries: tcDNSBackendsMaxEntries,
	}
}

func addDNSBackendsReplacement(opts *ebpf.CollectionOptions) (*ebpf.Map, error) {
	m, err := openOrCreateDNSBackendsMap()
	if err != nil {
		return nil, err
	}
	opts.MapReplacements[tcDNSBackendsName] = m
	return m, nil
}

func openOrCreateDNSBackendsMap() (*ebpf.Map, error) {
	if err := ensureBPFFSMounted("/sys/fs/bpf"); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(tcPinRoot, 0755); err != nil {
		return nil, fmt.Errorf("create TC pin directory %s: %w", tcPinRoot, err)
	}

	m, err := openDNSBackendsMap()
	if err == nil || !errors.Is(err, os.ErrNotExist) {
		return m, err
	}

	m, err = ebpf.NewMap(dnsBackendsMapSpec())
	if err != nil {
		return nil, fmt.Errorf("create shared DNS backends map: %w", err)
	}
	if err := m.Pin(tcDNSBackendsPath); err != nil {
		m.Close()
		if errors.Is(err, os.ErrExist) {
			return openDNSBackendsMap()
		}
		return nil, fmt.Errorf("pin shared DNS backends map: %w", err)
	}
	return m, nil
}

func openDNSBackendsMap() (*ebpf.Map, error) {
	m, err := ebpf.LoadPinnedMap(tcDNSBackendsPath, nil)
	if err != nil {
		return nil, fmt.Errorf("open pinned DNS backends map: %w", err)
	}
	if err := dnsBackendsMapSpec().Compatible(m); err != nil {
		m.Close()
		return nil, fmt.Errorf("pinned DNS backends map is incompatible: %w", err)
	}
	return m, nil
}

// ReplaceDNSBackends publishes the approved CoreDNS backend addresses for both
// Service forwarding programs on this node. Withdrawals are applied before new
// entries so a partially failed replacement cannot introduce new stale grants.
func ReplaceDNSBackends(ips []netip.Addr) error {
	desired, err := dnsBackendKeys(ips)
	if err != nil {
		return err
	}

	tcLoadMu.Lock()
	defer tcLoadMu.Unlock()
	m, err := openOrCreateDNSBackendsMap()
	if err != nil {
		return err
	}
	defer m.Close()

	var stale []uint32
	var key uint32
	var value uint8
	entries := m.Iterate()
	for entries.Next(&key, &value) {
		if _, keep := desired[key]; keep {
			delete(desired, key)
		} else {
			stale = append(stale, key)
		}
	}
	if err := entries.Err(); err != nil {
		return fmt.Errorf("list existing DNS backend addresses: %w", err)
	}
	for _, key := range stale {
		if err := m.Delete(key); err != nil && !errors.Is(err, ebpf.ErrKeyNotExist) {
			return fmt.Errorf("remove withdrawn DNS backend %s: %w", u32ToIP(key), err)
		}
	}
	for key := range desired {
		if err := m.Update(key, uint8(1), ebpf.UpdateAny); err != nil {
			return fmt.Errorf("publish DNS backend %s: %w", u32ToIP(key), err)
		}
	}
	return nil
}

func dnsBackendKeys(ips []netip.Addr) (map[uint32]struct{}, error) {
	keys := make(map[uint32]struct{}, len(ips))
	for _, ip := range ips {
		ip = ip.Unmap()
		if !ip.Is4() || !ip.IsGlobalUnicast() {
			return nil, fmt.Errorf("DNS backend %s must be an IPv4 unicast address", ip)
		}
		bytes := ip.As4()
		keys[binary.NativeEndian.Uint32(bytes[:])] = struct{}{}
	}
	if len(keys) > tcDNSBackendsMaxEntries {
		return nil, fmt.Errorf("too many DNS backend addresses: %d exceeds %d", len(keys), tcDNSBackendsMaxEntries)
	}
	return keys, nil
}
