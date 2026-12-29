package loader

import (
	"errors"
	"fmt"
	"math"
	"net/netip"

	"github.com/cilium/ebpf"
	"golang.org/x/sys/unix"
)

// Keep in sync with service_selector.h and the NAT slot map.
const (
	serviceSelectorsName = "tc_svc_select"
	selectorCapacity     = 65536
	ServiceSlotMax       = 4095
)

// ServiceFrontend identifies one IPv4 TCP or UDP Service port. Group is the
// nonzero ID of its source grant in this snapshot. Count is the number of
// one-based backend slots available to the NAT hook.
type ServiceFrontend struct {
	VIP      netip.Addr
	Protocol uint8
	Port     uint16
	Group    uint32
	Count    uint16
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
	Pad      uint8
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

// Protected by tcLoadMu. Checking the ID requires no additional handle or
// BPF_MAP_GET_FD_BY_ID privileges.
var activeSelectorID ebpf.MapID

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
	id, err := publishServiceSelectors(outer, rows)
	if err == nil {
		activeSelectorID = id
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
	if id == 0 || id != activeSelectorID {
		return fmt.Errorf("Service selector snapshot changed: got ID %d, want %d", id, activeSelectorID)
	}
	return nil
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
		return 0, fmt.Errorf("publish Service selectors: %w", err)
	}
	return id, nil
}

func serviceSelectorRows(frontends []ServiceFrontend, members []ServiceMember) (map[selectorKey]selectorValue, error) {
	if frontends == nil {
		if len(members) != 0 {
			return nil, errors.New("Service selectors disabled with nonempty members")
		}
		return nil, nil
	}
	if len(frontends) > selectorCapacity-len(members) {
		return nil, fmt.Errorf("Service selectors exceed capacity %d", selectorCapacity)
	}
	rows := make(map[selectorKey]selectorValue, len(frontends)+len(members))
	for _, f := range frontends {
		if !f.VIP.Is4() || !f.VIP.IsGlobalUnicast() || f.Port == 0 ||
			(f.Protocol != unix.IPPROTO_TCP && f.Protocol != unix.IPPROTO_UDP) ||
			f.Group == 0 || f.Count == 0 || f.Count > ServiceSlotMax {
			return nil, fmt.Errorf("invalid Service frontend %+v", f)
		}
		key := selectorKey{IP: f.VIP.As4(), Port: f.Port, Protocol: f.Protocol}
		if _, exists := rows[key]; exists {
			return nil, fmt.Errorf("duplicate Service frontend %+v", f)
		}
		rows[key] = selectorValue{Group: f.Group, Count: uint32(f.Count)}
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
