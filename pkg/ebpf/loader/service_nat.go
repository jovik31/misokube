package loader

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"sync/atomic"
	"time"

	"github.com/cilium/ebpf"
	"golang.org/x/sys/unix"
)

// These path and row numbers are shared with service_nat.h.
const (
	ServicePod uint8 = iota
	ServiceHost
	ServiceNodePort
	ServiceMasquerade
)
const (
	rowPrefix uint8 = iota + 4
	rowLocal
	rowSource
	rowVIP
	rowLegacy
	rowAPI
	rowNode
	rowNodePort
	rowHost
	rowEdge
	rowSlot
	rowGrant     = 17
	rowPodPrefix = 20
)

// RemotePodIfIndex matches the remote identity marker in tc_podIDs.
// Zero is reserved for endpoints on the host network.
const RemotePodIfIndex = ^uint32(0)

type ServiceTarget struct {
	IP      netip.Addr
	Port    uint16
	IfIndex uint32
}
type ServiceSource struct {
	IP         netip.Addr
	IfIndex    uint32
	Generation uint32
	Tenant     string
	Legacy     bool
	API        netip.AddrPort
}
type ServiceVIP struct {
	IP     netip.Addr
	Tenant string
}

// ServiceSnapshot combines NAT, the two directions of each grant, direct
// egress exceptions and attribution in the same immutable inner map.
type ServiceSnapshot struct {
	CIDR, PodCIDR netip.Prefix
	NodeIP, VTEP  netip.Addr
	Frontends     []ServiceFrontend
	Members       []ServiceMember
	Sources       []ServiceSource
	VIPs          []ServiceVIP
	Nodes         []netip.Addr
}

// Layout of svc_reservation in service_flow.h.
type serviceReservation struct {
	Release                      uint64
	ISN, PriorISN, ACK, HasPrior uint32
}

func servicePin(name string, typ ebpf.MapType, key, value, capacity uint32) *tcMapPin {
	return &tcMapPin{path: tcPinRoot + "/" + name, spec: &ebpf.MapSpec{Name: name, Type: typ, KeySize: key, ValueSize: value, MaxEntries: capacity}}
}

var (
	nativeServices atomic.Bool
	serviceLease   = servicePin("tc_svc_lease", ebpf.Array, 4, 8, 1)
	natPins        = []*tcMapPin{
		serviceLease,
		servicePin("tc_svc_fwd", ebpf.LRUHash, 16, 40, 65536),
		servicePin("tc_svc_rev", ebpf.LRUHash, 16, 16, 65536),
		servicePin("tc_svc_return", ebpf.LRUHash, 16, 16, 65536),
		servicePin("tc_svc_stats", ebpf.PerCPUArray, 4, 8, 12),
		servicePin("tc_svc_ports", ebpf.Hash, 16, 24, 131072),
		servicePin("tc_svc_busy", ebpf.Array, 4, 4, 16384),
		servicePin("tc_svc_life", ebpf.PerCPUArray, 4, 8, 7),
		servicePin("tc_svc_limits", ebpf.Array, 4, 8, 1),
		serviceQuotaPin("tc_svc_quota", 64, 32),
		serviceQuotaPin("tc_svc_charge", 16, 84),
	}
)

// Call once during bootstrap, before recovering any existing attachment.
// Separate objects avoid resolving the legacy conntrack kfuncs in this mode.
func EnableNativeServices() { nativeServices.Store(true) }

func addNATMaps(opts *ebpf.CollectionOptions) (func(), error) {
	var opened []*ebpf.Map
	closeMaps := func() {
		for _, m := range opened {
			m.Close()
		}
	}
	for _, pin := range natPins {
		m, err := pin.open(true)
		if err != nil {
			closeMaps()
			return nil, err
		}
		opts.MapReplacements[pin.spec.Name] = m
		opened = append(opened, m)
	}
	return closeMaps, nil
}

func loadServiceHooks() (*ebpf.Collection, error) {
	tcLoadMu.Lock()
	defer tcLoadMu.Unlock()
	spec, err := loadHostNative()
	if err != nil {
		return nil, err
	}
	pods, err := openOrCreateSharedTcPodIDsMap()
	if err != nil {
		return nil, err
	}
	defer pods.Close()
	opts := ebpf.CollectionOptions{MapReplacements: map[string]*ebpf.Map{"tc_podIDs": pods}}
	for _, pin := range []*tcMapPin{&serviceSelectors, &serviceAffinity} {
		m, err := pin.open(true)
		if err != nil {
			return nil, err
		}
		defer m.Close()
		opts.MapReplacements[pin.spec.Name] = m
	}
	closeMaps, err := addNATMaps(&opts)
	if err != nil {
		return nil, err
	}
	defer closeMaps()
	return ebpf.NewCollectionWithOptions(spec, opts)
}

func addressWord(ip netip.Addr) uint32 { return binary.NativeEndian.Uint32(ip.AsSlice()) }

// PrepareMasqueradeMigration fences the previous agent's grants before
// removing the legacy rule. Leave the selector snapshot intact so an
// interrupted migration is retried. Fresh nodes and normal restarts skip it.
func PrepareMasqueradeMigration() (bool, error) {
	outer, err := ebpf.LoadPinnedMap(serviceSelectors.path, &ebpf.LoadPinOptions{ReadOnly: true})
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer outer.Close()
	var rows *ebpf.Map
	if err := outer.Lookup(uint32(0), &rows); err != nil {
		if errors.Is(err, ebpf.ErrKeyNotExist) {
			return false, nil
		}
		return false, err
	}
	defer rows.Close()
	var prefix selectorValue
	err = rows.Lookup(selectorKey{Kind: rowPodPrefix}, &prefix)
	if errors.Is(err, ebpf.ErrKeyNotExist) {
		return true, setNativeLease(0)
	}
	return false, err
}

func nativeRows(s ServiceSnapshot) (map[selectorKey]selectorValue, error) {
	if !s.CIDR.IsValid() || !s.CIDR.Addr().Is4() || s.CIDR.Bits() == 0 || s.CIDR != s.CIDR.Masked() ||
		!s.NodeIP.Is4() || !s.VTEP.Is4() || !s.NodeIP.IsGlobalUnicast() || !s.VTEP.IsGlobalUnicast() ||
		s.CIDR.Contains(s.NodeIP) || s.CIDR.Contains(s.VTEP) {
		return nil, fmt.Errorf("invalid Service routing addresses")
	}
	pods := make([]ServiceFrontend, 0, len(s.Frontends))
	for _, f := range s.Frontends {
		if f.Path == ServicePod {
			pods = append(pods, f)
		}
	}
	rows, err := serviceSelectorRows(pods, s.Members)
	if err != nil {
		return nil, err
	}
	rows[selectorKey{Kind: rowPrefix}] = selectorValue{Group: addressWord(s.CIDR.Addr()), Count: binary.NativeEndian.Uint32(net.CIDRMask(s.CIDR.Bits(), 32))}
	rows[selectorKey{Kind: rowLocal}] = selectorValue{Group: addressWord(s.NodeIP), Count: addressWord(s.VTEP)}
	// A zero mask explicitly disables masquerading for routed Pod networks.
	var prefix selectorValue
	if s.PodCIDR.IsValid() {
		if !s.PodCIDR.Contains(s.VTEP) || s.PodCIDR.Contains(s.NodeIP) ||
			s.PodCIDR.Overlaps(s.CIDR) || s.PodCIDR != s.PodCIDR.Masked() {
			return nil, fmt.Errorf("invalid masquerade Pod CIDR %s", s.PodCIDR)
		}
		prefix = selectorValue{Group: addressWord(s.PodCIDR.Addr()), Count: binary.NativeEndian.Uint32(net.CIDRMask(s.PodCIDR.Bits(), 32))}
	}
	rows[selectorKey{Kind: rowPodPrefix}] = prefix
	// These IDs classify denials only. Authorization uses the membership
	// corresponding to the exact frontend, including shared DNS exceptions.
	tenants := map[string]uint32{"": 0}
	owner := func(name string) uint32 {
		if id, ok := tenants[name]; ok {
			return id
		}
		id := uint32(len(tenants))
		tenants[name] = id
		return id
	}
	for _, v := range s.VIPs {
		if !s.CIDR.Contains(v.IP) {
			return nil, fmt.Errorf("observed VIP %s outside Service range", v.IP)
		}
		rows[selectorKey{IP: v.IP.As4(), Kind: rowVIP}] = selectorValue{Group: owner(v.Tenant)}
	}
	for _, n := range s.Nodes {
		if !n.Is4() || !n.IsGlobalUnicast() {
			return nil, fmt.Errorf("invalid node IP %s", n)
		}
		rows[selectorKey{IP: n.As4(), Kind: rowNode}] = selectorValue{}
	}
	for _, src := range s.Sources {
		if !src.IP.Is4() || !src.IP.IsGlobalUnicast() || src.IfIndex == 0 || s.CIDR.Contains(src.IP) ||
			(s.PodCIDR.IsValid() && !s.PodCIDR.Contains(src.IP)) {
			return nil, fmt.Errorf("invalid local source %v", src)
		}
		key := selectorKey{Kind: rowSource, IP: src.IP.As4(), IfIndex: src.IfIndex}
		if _, ok := rows[key]; ok {
			return nil, fmt.Errorf("duplicate source %s", src.IP)
		}
		rows[key] = selectorValue{Group: owner(src.Tenant), Count: src.Generation}
		if src.Legacy {
			key.Kind = rowLegacy
			rows[key] = selectorValue{}
		}
		if src.API.IsValid() {
			if !src.API.Addr().Is4() || src.API.Port() == 0 {
				return nil, fmt.Errorf("invalid host API %s", src.API)
			}
			key.Kind, key.Group, key.Port = rowAPI, addressWord(src.API.Addr()), src.API.Port()
			rows[key] = selectorValue{}
		}
	}
	for _, f := range s.Frontends {
		if f.Path > ServiceNodePort || !f.VIP.Is4() || f.Port == 0 || (f.Protocol != unix.IPPROTO_TCP && f.Protocol != unix.IPPROTO_UDP) ||
			len(f.Targets) != int(f.Count) || f.Count == 0 || f.Count > ServiceSlotMax || f.Generation == 0 ||
			(f.Path != ServiceNodePort && !s.CIDR.Contains(f.VIP)) ||
			(f.Path == ServiceNodePort && (f.Protocol != unix.IPPROTO_TCP || f.VIP != s.NodeIP)) {
			return nil, fmt.Errorf("invalid native frontend %s:%d", f.VIP, f.Port)
		}
		key := selectorKey{IP: f.VIP.As4(), Protocol: f.Protocol, Port: f.Port}
		if f.Path != ServicePod {
			key.Kind = rowHost
			if f.Path == ServiceNodePort {
				key.Kind = rowEdge
				rows[selectorKey{Kind: rowNodePort, Port: f.Port}] = selectorValue{}
			}
			if _, exists := rows[key]; exists || f.AffinityTimeoutSeconds != 0 {
				return nil, fmt.Errorf("ambiguous or unsupported host frontend %s:%d", f.VIP, f.Port)
			}
			rows[key] = selectorValue{Count: uint32(f.Count)}
		}
		for i, t := range f.Targets {
			if !t.IP.Is4() || !t.IP.IsGlobalUnicast() || s.CIDR.Contains(t.IP) || t.Port == 0 ||
				(f.Path == ServiceNodePort && t.IfIndex == 0) {
				return nil, fmt.Errorf("invalid target %s:%d", t.IP, t.Port)
			}
			if len(rows)+2 > selectorCapacity {
				return nil, fmt.Errorf("service policy exceeds %d rows", selectorCapacity)
			}
			key.Kind, key.Group, key.IfIndex = rowSlot+f.Path, uint32(i+1), 0
			rows[key] = selectorValue{Group: addressWord(t.IP), Count: uint32(t.Port)}
			key.Kind, key.Group, key.IfIndex = rowGrant+f.Path, addressWord(t.IP), uint32(t.Port)
			if _, exists := rows[key]; exists {
				return nil, fmt.Errorf("duplicate Service backend %v", t)
			}
			rows[key] = selectorValue{Group: f.Generation, Count: t.IfIndex}
		}
	}
	if len(rows) > selectorCapacity {
		return nil, fmt.Errorf("service policy exceeds %d rows", selectorCapacity)
	}
	return rows, nil
}

const NativeServiceLease = 45 * time.Second

// ErrNativeServiceState marks local state that only the deny-first
// startup sequence can reconstruct safely if a fresh publication fails.
var ErrNativeServiceState = errors.New("native Service kernel state unavailable")

func validateNativeDeadline(until uint64) error {
	var now unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &now); err != nil {
		return err
	}
	if until <= uint64(now.Nano()) || until > uint64(now.Nano())+uint64(NativeServiceLease) {
		return fmt.Errorf("invalid or expired native Service lease deadline %d", until)
	}
	return nil
}

func setNativeLease(until uint64) error {
	// Bootstrap publishes an empty snapshot before installing the hooks.
	lease, err := serviceLease.open(until == 0)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNativeServiceState, err)
	}
	defer lease.Close()
	if until != 0 {
		if err := validateNativeDeadline(until); err != nil {
			return err
		}
	}
	if err := lease.Put(uint32(0), until); err != nil {
		return fmt.Errorf("%w: write Service lease: %w", ErrNativeServiceState, err)
	}
	return nil
}

func checkNativeMaps() error {
	for _, pin := range natPins {
		m, err := pin.open(false)
		if err != nil {
			return err
		}
		m.Close()
	}
	return CheckServiceHooks()
}

// ReplaceNativeServices swaps a fully built snapshot. Even when a NAT pin
// is lost, the empty snapshot must fence grants held by attached programs.
// The CLOCK_BOOTTIME deadline is fixed before the API read begins.
func ReplaceNativeServices(s ServiceSnapshot, until uint64) error {
	rows, err := nativeRows(s)
	if err != nil {
		return err
	}
	live := len(s.Sources) != 0 || len(s.Frontends) != 0
	if live {
		if err := checkNativeMaps(); err != nil {
			return fmt.Errorf("%w: %w", ErrNativeServiceState, err)
		}
		cache, err := serviceAffinity.open(false)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrNativeServiceState, err)
		}
		cache.Close()
		if err := validateNativeDeadline(until); err != nil {
			return err
		}
	} else {
		until = 0
	}
	tcLoadMu.Lock()
	defer tcLoadMu.Unlock()
	outer, err := serviceSelectors.open(true)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNativeServiceState, err)
	}
	defer outer.Close()
	id, err := publishServiceSelectors(outer, rows)
	if err != nil {
		return err
	}
	activeSelectors.Store(&selectorPublication{id, uint32(len(rows))})
	return setNativeLease(until)
}

func RenewNativeServices(until uint64) error {
	if until == 0 {
		return errors.New("missing native Service lease deadline")
	}
	if err := CheckServiceSelectors(); err != nil {
		return fmt.Errorf("%w: %w", ErrNativeServiceState, err)
	}
	if err := checkNativeMaps(); err != nil {
		return fmt.Errorf("%w: %w", ErrNativeServiceState, err)
	}
	return setNativeLease(until)
}
