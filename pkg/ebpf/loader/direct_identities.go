package loader

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"sync"

	"github.com/cilium/ebpf"
	"golang.org/x/sys/unix"
)

const (
	directIdentitiesName = "tc_direct_ids"
	directIdentitiesPath = tcPinRoot + "/" + directIdentitiesName
)

// PodEndpointCapacity is the number of local and remote slots shared by tc_podIDs.
const PodEndpointCapacity = int(tcPodIDsMaxEntries)

// A userspace map-in-map lookup reads an ID and then opens a descriptor
// for it. Serializing that lookup with publication prevents a valid ID
// from disappearing between the two syscalls. Packet lookups stay in TC.
var directPublication sync.RWMutex

type directIdentity struct {
	Tenant  [64]byte
	Expires uint64
}

func directIdentitiesSpec() *ebpf.MapSpec {
	return &ebpf.MapSpec{
		Name: directIdentitiesName, Type: ebpf.ArrayOfMaps, KeySize: 4, ValueSize: 4, MaxEntries: 1,
		InnerMap: &ebpf.MapSpec{
			Name: "direct_ids", Type: ebpf.Hash, KeySize: 4, ValueSize: 72, MaxEntries: tcPodIDsMaxEntries,
		},
	}
}

// Only called with tcLoadMu held.
func openOrCreateDirectIdentities() (*ebpf.Map, error) {
	m, err := ebpf.LoadPinnedMap(directIdentitiesPath, nil)
	if err == nil {
		if err := directIdentitiesSpec().Compatible(m); err != nil {
			m.Close()
			return nil, fmt.Errorf("incompatible pinned direct identities map: %w", err)
		}
		return m, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("open direct identities map: %w", err)
	}
	if err := ensureBPFFSMounted(BPFFSRoot); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(tcPinRoot, 0755); err != nil {
		return nil, err
	}
	m, err = ebpf.NewMap(directIdentitiesSpec())
	if err != nil {
		return nil, fmt.Errorf("create direct identities map: %w", err)
	}
	if err := m.Pin(directIdentitiesPath); err != nil {
		m.Close()
		return nil, fmt.Errorf("pin direct identities map: %w", err)
	}
	return m, nil
}

func addDirectIdentitiesReplacement(opts *ebpf.CollectionOptions) (*ebpf.Map, error) {
	m, err := openOrCreateDirectIdentities()
	if err == nil {
		opts.MapReplacements[directIdentitiesName] = m
	}
	return m, err
}

// ReplaceDirectIdentities atomically publishes one expiring API snapshot to
// both TC programs. A failed build never extends or partially replaces it.
// The deadline is expressed in nanoseconds on the kernel CLOCK_BOOTTIME.
func ReplaceDirectIdentities(identities map[netip.Addr]string, expires uint64) error {
	if len(identities) >= int(tcPodIDsMaxEntries) {
		return fmt.Errorf("direct Pod identities exceed capacity %d", tcPodIDsMaxEntries-1)
	}
	inner, err := ebpf.NewMap(directIdentitiesSpec().InnerMap)
	if err != nil {
		return err
	}
	defer inner.Close()
	if err := inner.Put(uint32(0), directIdentity{Expires: expires}); err != nil {
		return fmt.Errorf("publish direct policy deadline: %w", err)
	}
	for ip, tenant := range identities {
		if !ip.Is4() || !ip.IsGlobalUnicast() || tenant == "" || len(tenant) >= 64 {
			return fmt.Errorf("invalid direct Pod identity for %s", ip)
		}
		value := directIdentity{Expires: expires}
		copy(value.Tenant[:], tenant)
		if err := inner.Put(ip.As4(), value); err != nil {
			return fmt.Errorf("build direct Pod identity for %s: %w", ip, err)
		}
	}
	tcLoadMu.Lock()
	defer tcLoadMu.Unlock()
	outer, err := openOrCreateDirectIdentities()
	if err != nil {
		return err
	}
	defer outer.Close()
	directPublication.Lock()
	defer directPublication.Unlock()
	return outer.Put(uint32(0), inner)
}

// CheckDirectIdentities reports whether a current kernel snapshot is active.
func CheckDirectIdentities() error {
	outer, err := ebpf.LoadPinnedMap(directIdentitiesPath, nil)
	if err != nil {
		return fmt.Errorf("open pinned direct policy: %w", err)
	}
	defer outer.Close()
	directPublication.RLock()
	defer directPublication.RUnlock()
	var inner *ebpf.Map
	if err := outer.Lookup(uint32(0), &inner); err != nil {
		return fmt.Errorf("open active direct policy: %w", err)
	}
	defer inner.Close()
	var state directIdentity
	if err := inner.Lookup(uint32(0), &state); err != nil {
		return fmt.Errorf("read direct policy deadline: %w", err)
	}
	var now unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &now); err != nil {
		return err
	}
	if state.Expires <= uint64(now.Nano()) {
		return errors.New("direct Pod policy snapshot is stale")
	}
	return nil
}
