package loader

import (
	"errors"
	"fmt"
	"math"
	"net/netip"
	"sync/atomic"

	"github.com/cilium/ebpf"
	"golang.org/x/sys/unix"
)

// Keep in sync with service_selector.h and service_nat.h.
const (
	serviceSelectorsName = "tc_svc_select"
	serviceAffinityName  = "tc_svc_affinity"
	selectorCapacity     = 65536
	serviceSlotBits      = 12
	ServiceSlotMax       = 1<<serviceSlotBits - 1
)

// Additional rows share the atomically replaced selector map. The original
// frontend and member keys both have Kind zero.
const (
	selectorAllocation = iota + 1
	selectorSlotBackend
	selectorBackendSlot
	// Kinds 4–20 are used by nativeRows.
	selectorInfrastructure = 21
)

// ServiceFrontend identifies one IPv4 TCP or UDP Service port. Group is the
// nonzero source grant for Pod clients and zero for other paths. Count is the number of
// one-based backend slots available to the NAT hook.
type ServiceFrontend struct {
	Path       uint8
	Generation uint32
	Targets    []ServiceTarget
	VIP        netip.Addr
	Protocol   uint8
	Port       uint16
	Group      uint32
	Count      uint16

	// Infrastructure allows an authorized Pod frontend to use reserved
	// capacity. The frontend, member and backend grants remain mandatory.
	Infrastructure bool

	// ClientIP affinity uses the Service allocation and stable backend IDs.
	// BackendIDs follows the NAT slot order. Leave all three fields zero
	// when per-flow selection is requested.
	AffinityTimeoutSeconds uint32
	AffinityID             uint64
	BackendIDs             []uint64
}

// ServiceMember binds a verified local Pod attachment to a source grant.
type ServiceMember struct {
	IP      netip.Addr
	IfIndex uint32
	Group   uint32
}

// Addresses are in wire order. All other fields use native byte order.
type selectorKey struct {
	IP       [4]byte
	Group    uint32
	IfIndex  uint32
	Port     uint16
	Protocol uint8
	Kind     uint8
}

type selectorValue struct {
	Group uint32
	Count uint32
}

var serviceSelectors = tcMapPin{
	path: tcPinRoot + "/" + serviceSelectorsName,
	spec: &ebpf.MapSpec{
		Name: serviceSelectorsName, Type: ebpf.ArrayOfMaps, KeySize: 4, ValueSize: 4, MaxEntries: 1,
		InnerMap: &ebpf.MapSpec{
			Name: "svc_selectors", Type: ebpf.Hash, KeySize: 16, ValueSize: 8,
			MaxEntries: selectorCapacity, Flags: unix.BPF_F_NO_PREALLOC,
		},
	},
}

// All local Pod hooks share one bounded cache. Affinity state survives a
// refresh, a slot reorder and a daemon restart.
var serviceAffinity = tcMapPin{
	path: tcPinRoot + "/" + serviceAffinityName,
	spec: &ebpf.MapSpec{
		Name: serviceAffinityName, Type: ebpf.LRUHash, KeySize: 24, ValueSize: 24, MaxEntries: 65536,
	},
}

// Selector maps are immutable after publication. Publish their identity and
// row count together so monitoring can verify the active snapshot without
// holding tcLoadMu or needing BPF_MAP_GET_FD_BY_ID privileges.
type selectorPublication struct {
	id      ebpf.MapID
	entries uint32
}

var activeSelectors atomic.Pointer[selectorPublication]

func addServiceSelectorsReplacement(opts *ebpf.CollectionOptions) (*ebpf.Map, error) {
	m, err := serviceSelectors.open(true)
	if err == nil {
		opts.MapReplacements[serviceSelectorsName] = m
	}
	return m, err
}

// ReplaceServiceSelectors publishes one complete TC snapshot. A nil frontend
// slice disables selection (kube-proxy mode). An empty non-nil slice enables
// selection and clears all grants, including any inherited packet marks.
func ReplaceServiceSelectors(frontends []ServiceFrontend, members []ServiceMember) error {
	rows, err := serviceSelectorRows(frontends, members)
	if err != nil {
		return err
	}
	tcLoadMu.Lock()
	defer tcLoadMu.Unlock()
	outer, err := serviceSelectors.open(true)
	if err != nil {
		return err
	}
	defer outer.Close()
	if rows != nil {
		cache, err := serviceAffinity.open(true)
		if err != nil {
			// A lost pin must not prevent a deny-only withdrawal.
			if len(rows) == 0 {
				_, withdrawErr := publishServiceSelectors(outer, rows)
				return errors.Join(err, withdrawErr)
			}
			return err
		}
		cache.Close()
	}
	id, err := publishServiceSelectors(outer, rows)
	if err == nil {
		activeSelectors.Store(&selectorPublication{id, uint32(len(rows))})
	}
	return err
}

// CheckServiceSelectors requires the published snapshot to remain attached
// to the same pinned outer map used by the Pod and VXLAN programs.
func CheckServiceSelectors() error {
	tcLoadMu.Lock()
	defer tcLoadMu.Unlock()
	outer, err := serviceSelectors.open(false)
	if err != nil {
		return err
	}
	defer outer.Close()
	var id ebpf.MapID
	if err := outer.Lookup(uint32(0), &id); err != nil {
		return fmt.Errorf("lookup active Service selectors: %w", err)
	}
	var expected ebpf.MapID
	if current := activeSelectors.Load(); current != nil {
		expected = current.id
	}
	if id == 0 || id != expected {
		return fmt.Errorf("service selector snapshot changed: got ID %d, want %d", id, expected)
	}
	cache, err := serviceAffinity.open(false)
	if err != nil {
		return err
	}
	return cache.Close()
}

func publishServiceSelectors(outer *ebpf.Map, rows map[selectorKey]selectorValue) (ebpf.MapID, error) {
	if rows == nil {
		if err := outer.Delete(uint32(0)); err != nil && !errors.Is(err, ebpf.ErrKeyNotExist) {
			return 0, fmt.Errorf("disable Service selectors: %w", err)
		}
		return 0, nil
	}
	inner, err := ebpf.NewMap(serviceSelectors.spec.InnerMap)
	if err != nil {
		return 0, fmt.Errorf("create Service selector snapshot: %w", err)
	}
	defer inner.Close()
	info, err := inner.Info()
	if err != nil {
		return 0, fmt.Errorf("read Service selectors: %w", err)
	}
	id, ok := info.ID()
	if !ok || id == 0 {
		return 0, errors.New("missing Service selector map ID")
	}
	for key, value := range rows {
		if err := inner.Put(key, value); err != nil {
			return 0, fmt.Errorf("build Service selector for %s: %w", netip.AddrFrom4(key.IP), err)
		}
	}
	if err := outer.Put(uint32(0), inner); err != nil {
		return 0, fmt.Errorf("%w: publish Service selectors: %w", ErrNativeServiceState, err)
	}
	return id, nil
}

func serviceSelectorRows(frontends []ServiceFrontend, members []ServiceMember) (map[selectorKey]selectorValue, error) {
	if frontends == nil {
		if len(members) != 0 {
			return nil, errors.New("service selectors disabled with nonempty members")
		}
		return nil, nil
	}
	size := len(frontends) + len(members)
	if size > selectorCapacity {
		return nil, fmt.Errorf("service selectors exceed capacity %d", selectorCapacity)
	}
	for _, f := range frontends {
		if f.Infrastructure {
			if f.Path != ServicePod {
				return nil, fmt.Errorf("invalid infrastructure path for %s:%d", f.VIP, f.Port)
			}
			size++
		}
		if f.AffinityTimeoutSeconds == 0 {
			if f.AffinityID != 0 || len(f.BackendIDs) != 0 {
				return nil, fmt.Errorf("unexpected affinity metadata for %s:%d", f.VIP, f.Port)
			}
		} else {
			if f.AffinityTimeoutSeconds > 86400 || f.AffinityID == 0 || len(f.BackendIDs) != int(f.Count) {
				return nil, fmt.Errorf("invalid ClientIP affinity for %s:%d", f.VIP, f.Port)
			}
			size += 1 + 2*len(f.BackendIDs)
		}
		if size > selectorCapacity {
			return nil, fmt.Errorf("service selectors including metadata exceed capacity %d", selectorCapacity)
		}
	}
	rows := make(map[selectorKey]selectorValue, size)
	for _, f := range frontends {
		if !f.VIP.Is4() || !f.VIP.IsGlobalUnicast() || f.Port == 0 ||
			(f.Protocol != unix.IPPROTO_TCP && f.Protocol != unix.IPPROTO_UDP) ||
			f.Group == 0 || f.Count == 0 || f.Count > ServiceSlotMax {
			return nil, fmt.Errorf("invalid Service frontend %s:%d protocol %d", f.VIP, f.Port, f.Protocol)
		}
		key := selectorKey{IP: f.VIP.As4(), Port: f.Port, Protocol: f.Protocol}
		if _, exists := rows[key]; exists {
			return nil, fmt.Errorf("duplicate Service frontend %s:%d protocol %d", f.VIP, f.Port, f.Protocol)
		}
		// Keep the existing map layout. Twelve bits identify the one-based
		// slot and the remaining twenty carry the idle timeout in seconds.
		rows[key] = selectorValue{Group: f.Group, Count: uint32(f.Count) | f.AffinityTimeoutSeconds<<serviceSlotBits}
		if f.Infrastructure {
			marker := key
			marker.Kind = selectorInfrastructure
			rows[marker] = selectorValue{}
		}
		if f.AffinityTimeoutSeconds != 0 {
			if err := addAffinityRows(rows, key, f); err != nil {
				return nil, err
			}
		}
	}
	for _, member := range members {
		if !member.IP.Is4() || !member.IP.IsGlobalUnicast() || member.Group == 0 ||
			member.IfIndex == 0 || member.IfIndex > math.MaxInt32 {
			return nil, fmt.Errorf("invalid Service member %+v", member)
		}
		key := selectorKey{IP: member.IP.As4(), Group: member.Group, IfIndex: member.IfIndex}
		if _, exists := rows[key]; exists {
			return nil, fmt.Errorf("duplicate Service member %+v", member)
		}
		rows[key] = selectorValue{}
	}
	return rows, nil
}

// Each metadata row uses the same VIP, port and protocol as its frontend.
// The two 32-bit words encode a stable 64-bit ID in the key or value.
func addAffinityRows(rows map[selectorKey]selectorValue, key selectorKey, f ServiceFrontend) error {
	key.Kind = selectorAllocation
	rows[key] = selectorValue{Group: uint32(f.AffinityID), Count: uint32(f.AffinityID >> 32)}
	for i, id := range f.BackendIDs {
		slot := uint32(i + 1)
		key.Kind, key.Group, key.IfIndex = selectorBackendSlot, uint32(id), uint32(id>>32)
		if _, exists := rows[key]; exists || id == 0 {
			return fmt.Errorf("invalid or duplicate backend identity for %s:%d", f.VIP, f.Port)
		}
		rows[key] = selectorValue{Count: slot}
		key.Kind, key.Group, key.IfIndex = selectorSlotBackend, slot, 0
		rows[key] = selectorValue{Group: uint32(id), Count: uint32(id >> 32)}
	}
	return nil
}
