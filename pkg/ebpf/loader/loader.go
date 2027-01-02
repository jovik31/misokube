package loader

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	"github.com/cilium/ebpf"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// Action constants matching the BPF program defines.
const (
	tcPinRoot                    = BPFFSRoot + "/misokube/tc"
	tcPodIDsMapPath              = tcPinRoot + "/tc_podIDs"
	tcVXLANIfIndexMapPath        = tcPinRoot + "/tc_vxlan_ifindex"
	tcPodIDsMaxEntries    uint32 = 4096
	tcFlagConntrack       uint32 = 1 << 0
	tcPodIDsValueSize     uint32 = 68
	defaultTenantName            = "default"
)

type tcPodIDValue struct {
	Tenant      [64]byte
	VethIfindex uint32
}

// TCFirewall manages the Pod TC ingress program lifecycle.
//
// It owns the ingress filter it attaches, but it does not own the interface's
// clsact qdisc. clsact is shared TC infrastructure and may be used by other
// programs on the same interface.
type TCFirewall struct {
	objs tcFirewallObjects

	ingressFilter *netlink.BpfFilter

	iface string

	closeOnce sync.Once
	closeErr  error
}

// NodeRouter manages the node-level TC ingress program lifecycle.
//
// Like TCFirewall, it owns only its ingress filter and BPF object handles, not
// the interface's clsact qdisc.
type NodeRouter struct {
	objs      nodeRouterObjects
	peerVTEPs *ebpf.Map
	peerWork  peerWorkspace

	ingressFilter *netlink.BpfFilter
	ingressID     ebpf.ProgramID

	iface string

	closeOnce sync.Once
	closeErr  error
}

var tcLoadMu sync.Mutex

func tcPodIDsMapSpec() *ebpf.MapSpec {
	return &ebpf.MapSpec{
		Name:       "tc_podIDs",
		Type:       ebpf.Hash,
		KeySize:    4,
		ValueSize:  tcPodIDsValueSize,
		MaxEntries: tcPodIDsMaxEntries,
	}
}

func tcVXLANIfIndexMapSpec() *ebpf.MapSpec {
	return &ebpf.MapSpec{
		// Kernel BPF object names are shorter than our descriptive bpffs pin
		// path. Map replacement is keyed by the ELF symbol, not this kernel
		// object name.
		Name:       "tc_vxlan_ifidx",
		Type:       ebpf.Array,
		KeySize:    4,
		ValueSize:  4,
		MaxEntries: 1,
	}
}

// prepareTcCollectionSpec validates the node-wide shared maps used by the TC
// datapath and keeps program-instance maps private to each loaded program.
func prepareTcCollectionSpec(
	spec *ebpf.CollectionSpec,
	programName string,
	requireVXLANIfIndex bool,
) error {
	mapSpec, ok := spec.Maps["tc_podIDs"]
	if !ok || mapSpec == nil {
		return fmt.Errorf(
			"%s: tc_podIDs map is missing from collection spec",
			programName,
		)
	}

	want := tcPodIDsMapSpec()
	if mapSpec.Type != want.Type ||
		mapSpec.KeySize != want.KeySize ||
		mapSpec.ValueSize != want.ValueSize ||
		mapSpec.MaxEntries != want.MaxEntries ||
		mapSpec.Flags != want.Flags {
		return fmt.Errorf(
			"%s: tc_podIDs map is incompatible: got %s, want %s",
			programName,
			mapSpec,
			want,
		)
	}

	// tc_podIDs is injected explicitly through MapReplacements. Disable the
	// ELF's pin-by-name behavior for this map so there is exactly one
	// ownership path for the shared map.
	mapSpec.Pinning = ebpf.PinNone

	if requireVXLANIfIndex {
		vxlanMapSpec, ok := spec.Maps["tc_vxlan_ifindex"]
		if !ok || vxlanMapSpec == nil {
			return fmt.Errorf("%s: tc_vxlan_ifindex map is missing from collection spec", programName)
		}

		wantVXLAN := tcVXLANIfIndexMapSpec()
		if vxlanMapSpec.Type != wantVXLAN.Type ||
			vxlanMapSpec.KeySize != wantVXLAN.KeySize ||
			vxlanMapSpec.ValueSize != wantVXLAN.ValueSize ||
			vxlanMapSpec.MaxEntries != wantVXLAN.MaxEntries ||
			vxlanMapSpec.Flags != wantVXLAN.Flags {
			return fmt.Errorf(
				"%s: tc_vxlan_ifindex map is incompatible: got %s, want %s",
				programName,
				vxlanMapSpec,
				wantVXLAN,
			)
		}

		vxlanMapSpec.Pinning = ebpf.PinNone
	}

	// These maps are program-instance state. Do not let their ELF
	// LIBBPF_PIN_BY_NAME declarations accidentally make them node-global.
	for _, name := range []string{"tc_iface_cfg", "tc_stats"} {
		if privateMap := spec.Maps[name]; privateMap != nil {
			privateMap.Pinning = ebpf.PinNone
		}
	}

	return nil
}

func openOrCreateSharedTcPodIDsMap() (*ebpf.Map, error) {
	if err := ensureBPFFSMounted(BPFFSRoot); err != nil {
		return nil, err
	}

	if err := os.MkdirAll(tcPinRoot, 0755); err != nil {
		return nil, fmt.Errorf(
			"create TC pin directory %s: %w",
			tcPinRoot,
			err,
		)
	}

	m, err := ebpf.LoadPinnedMap(tcPodIDsMapPath, nil)
	if err == nil {
		if err := tcPodIDsMapSpec().Compatible(m); err != nil {
			m.Close()
			return nil, fmt.Errorf(
				"pinned tc_podIDs map %s is incompatible: %w",
				tcPodIDsMapPath,
				err,
			)
		}
		return m, nil
	}
	if !errors.Is(err, os.ErrNotExist) &&
		!errors.Is(err, unix.ENOENT) {
		return nil, fmt.Errorf(
			"open pinned tc_podIDs map %s: %w",
			tcPodIDsMapPath,
			err,
		)
	}

	m, err = ebpf.NewMap(tcPodIDsMapSpec())
	if err != nil {
		return nil, fmt.Errorf("create shared tc_podIDs map: %w", err)
	}

	if err := m.Pin(tcPodIDsMapPath); err == nil {
		return m, nil
	} else if !errors.Is(err, os.ErrExist) && !errors.Is(err, unix.EEXIST) {
		m.Close()
		return nil, fmt.Errorf(
			"pin shared tc_podIDs map %s: %w",
			tcPodIDsMapPath,
			err,
		)
	}

	// Another goroutine/process won the create-and-pin race. Reopen the map
	// that is now pinned and use that canonical kernel object.
	m.Close()

	m, err = ebpf.LoadPinnedMap(tcPodIDsMapPath, nil)
	if err != nil {
		return nil, fmt.Errorf(
			"reopen shared tc_podIDs map %s: %w",
			tcPodIDsMapPath,
			err,
		)
	}
	if err := tcPodIDsMapSpec().Compatible(m); err != nil {
		m.Close()
		return nil, fmt.Errorf(
			"reopened tc_podIDs map %s is incompatible: %w",
			tcPodIDsMapPath,
			err,
		)
	}

	return m, nil
}

var vxlanRedirect = tcMapPin{path: tcVXLANIfIndexMapPath, spec: tcVXLANIfIndexMapSpec()}

// TC programs retain a reference to their original map even if the pin is
// removed. Only startup recovery reloads all surviving programs, so loaders
// and policy publishers must agree on one kernel ID for the daemon lifetime.
type tcMapPin struct {
	mu   sync.Mutex
	path string
	spec *ebpf.MapSpec
	id   atomic.Uint32 // Readers can verify the binding without taking the writer lock.
}

func (p *tcMapPin) open(bootstrap bool) (*ebpf.Map, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	name := filepath.Base(p.path)
	expected := ebpf.MapID(p.id.Load())
	if expected == 0 {
		if !bootstrap {
			return nil, fmt.Errorf("%s has not been initialized", name)
		}
		if err := ensureBPFFSMounted(BPFFSRoot); err != nil {
			return nil, err
		}
		if err := os.MkdirAll(filepath.Dir(p.path), 0755); err != nil {
			return nil, fmt.Errorf("create pin directory for %s: %w", p.path, err)
		}
	}
	m, err := ebpf.LoadPinnedMap(p.path, nil)
	if expected == 0 && errors.Is(err, os.ErrNotExist) {
		m, err = ebpf.NewMap(p.spec)
		if err != nil {
			return nil, fmt.Errorf("create %s: %w", name, err)
		}
		if err = m.Pin(p.path); err != nil {
			m.Close()
			if !errors.Is(err, os.ErrExist) {
				return nil, fmt.Errorf("pin %s: %w", name, err)
			}
			m, err = ebpf.LoadPinnedMap(p.path, nil)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("open %s (expected map ID %d): %w", name, expected, err)
	}
	id, err := p.verify(m)
	if err != nil {
		m.Close()
		return nil, err
	}
	p.id.Store(uint32(id))
	return m, nil
}

// verify checks a handle against the pinned map ABI and any existing daemon
// binding. A metrics reader must never establish a new binding.
func (p *tcMapPin) verify(m *ebpf.Map) (ebpf.MapID, error) {
	name := filepath.Base(p.path)
	if err := p.spec.Compatible(m); err != nil {
		return 0, fmt.Errorf("incompatible %s: %w", name, err)
	}
	info, err := m.Info()
	if err != nil {
		return 0, fmt.Errorf("read %s info: %w", name, err)
	}
	id, ok := info.ID()
	expected := ebpf.MapID(p.id.Load())
	if !ok || id == 0 || (expected != 0 && id != expected) {
		return 0, fmt.Errorf("%s identity lost (expected %d, got %d), restart daemon to reload Pod TC", name, expected, id)
	}
	return id, nil
}

// WriteVXLANIfIndex publishes the node-wide VXLAN interface used by Pod TC
// programs for remote endpoint redirects.
func WriteVXLANIfIndex(ifIndex int) error {
	if ifIndex <= 0 {
		return fmt.Errorf("invalid VXLAN ifindex %d", ifIndex)
	}

	m, err := vxlanRedirect.open(true)
	if err != nil {
		return err
	}
	defer m.Close()

	key := uint32(0)
	value := uint32(ifIndex)
	if err := m.Update(key, value, ebpf.UpdateAny); err != nil {
		return fmt.Errorf("update tc_vxlan_ifindex to %d: %w", ifIndex, err)
	}
	return nil
}

// CheckVXLANIfIndex reads the live redirect target without recreating a lost pin.
func CheckVXLANIfIndex(ifIndex int) error {
	m, err := vxlanRedirect.open(false)
	if err != nil {
		return err
	}
	defer m.Close()
	var got uint32
	if err := m.Lookup(uint32(0), &got); err != nil {
		return fmt.Errorf("read VXLAN ifindex: %w", err)
	}
	if int(got) != ifIndex || got == 0 {
		return fmt.Errorf("VXLAN ifindex is %d, want %d", got, ifIndex)
	}
	return nil
}

func verifySameKernelMap(
	expected *ebpf.Map,
	actual *ebpf.Map,
) error {
	if expected == nil || actual == nil {
		return fmt.Errorf("cannot verify nil tc_podIDs map")
	}

	expectedInfo, err := expected.Info()
	if err != nil {
		return fmt.Errorf("read expected tc_podIDs map info: %w", err)
	}
	actualInfo, err := actual.Info()
	if err != nil {
		return fmt.Errorf("read loaded tc_podIDs map info: %w", err)
	}

	expectedID, ok := expectedInfo.ID()
	if !ok {
		return fmt.Errorf("kernel did not expose expected tc_podIDs map ID")
	}
	actualID, ok := actualInfo.ID()
	if !ok {
		return fmt.Errorf("kernel did not expose loaded tc_podIDs map ID")
	}

	if expectedID != actualID {
		return fmt.Errorf(
			"tc_podIDs map is not shared: expected map ID %d, loaded map ID %d",
			expectedID,
			actualID,
		)
	}

	return nil
}

func tcFirewallTenantConstants(tenant string) ([64]byte, uint32) {
	if len(tenant) > 63 {
		tenant = tenant[:63]
	}

	var tenantBytes [64]byte
	copy(tenantBytes[:], tenant)

	var isDefault uint32
	if tenant == defaultTenantName {
		isDefault = 1
	}

	return tenantBytes, isDefault
}

func loadTcFirewallObjectsWithTenant(obj interface{}, opts *ebpf.CollectionOptions, tenant string, serviceReplies bool) error {
	load := loadTcFirewall
	if serviceReplies {
		load = loadTcFirewallService
		if nativeServices.Load() {
			load = loadTcNative
		}
	}
	spec, err := load()
	if err != nil {
		return err
	}
	if err := prepareTcCollectionSpec(spec, "tc router", true); err != nil {
		return err
	}

	if tenant != "" {
		tenantBytes, _ := tcFirewallTenantConstants(tenant)

		tenantVar, ok := spec.Variables["my_tenant"]
		if !ok || tenantVar == nil {
			return fmt.Errorf("tc router: my_tenant variable is missing from collection spec")
		}
		if err := tenantVar.Set(tenantBytes); err != nil {
			return fmt.Errorf("set tc variable my_tenant: %w", err)
		}

	}

	return spec.LoadAndAssign(obj, opts)
}

func loadPreparedNodeRouterObjects(
	obj interface{},
	opts *ebpf.CollectionOptions,
	serviceReplies bool,
) error {
	load := loadNodeRouter
	if serviceReplies {
		load = loadNodeRouterService
		if nativeServices.Load() {
			load = loadNodeNative
		}
	}
	spec, err := load()
	if err != nil {
		return err
	}
	if err := prepareTcCollectionSpec(spec, "node router", false); err != nil {
		return err
	}
	return spec.LoadAndAssign(obj, opts)
}

// NewTCFirewall loads and attaches the Pod TC program to ingress on the given
// host-side veth.
//
// MIsoKube makes all Pod routing/isolation decisions on ingress. No MIsoKube egress
// program is attached. Any legacy MIsoKube egress filter from an older daemon is
// removed during attach.
//
// The returned object owns only its ingress filter and BPF object handles. It
// deliberately leaves clsact in place on Close.
func NewTCFirewall(ifaceName string, tenantName ...string) (*TCFirewall, error) {
	tenant := ""
	if len(tenantName) > 0 {
		tenant = tenantName[0]
	}
	return newTCFirewall(ifaceName, tenant, false)
}

func newTCFirewall(ifaceName, tenant string, serviceReplies bool) (*TCFirewall, error) {
	tcLoadMu.Lock()
	defer tcLoadMu.Unlock()

	nlLink, err := netlink.LinkByName(ifaceName)
	if err != nil {
		return nil, fmt.Errorf("lookup netlink %q: %w", ifaceName, err)
	}

	var objs tcFirewallObjects

	sharedPodIDs, err := openOrCreateSharedTcPodIDsMap()
	if err != nil {
		return nil, err
	}
	defer sharedPodIDs.Close()

	sharedVXLANIfIndex, err := vxlanRedirect.open(true)
	if err != nil {
		return nil, err
	}
	defer sharedVXLANIfIndex.Close()

	opts := &ebpf.CollectionOptions{
		MapReplacements: map[string]*ebpf.Map{
			"tc_podIDs":        sharedPodIDs,
			"tc_vxlan_ifindex": sharedVXLANIfIndex,
		},
	}
	if serviceReplies {
		backends, err := addDNSBackendsReplacement(opts)
		if err != nil {
			return nil, err
		}
		defer backends.Close()
		identities, err := addDirectIdentitiesReplacement(opts)
		if err != nil {
			return nil, err
		}
		defer identities.Close()
		selectors, err := addServiceSelectorsReplacement(opts)
		if err != nil {
			return nil, err
		}
		defer selectors.Close()
		affinity, err := serviceAffinity.open(true)
		if err != nil {
			return nil, err
		}
		defer affinity.Close()
		opts.MapReplacements[serviceAffinityName] = affinity
	}

	if serviceReplies && nativeServices.Load() {
		closeMaps, err := addNATMaps(opts)
		if err != nil {
			return nil, err
		}
		defer closeMaps()
	}

	if err := loadTcFirewallObjectsWithTenant(
		&objs,
		opts,
		tenant,
		serviceReplies,
	); err != nil {
		return nil, fmt.Errorf("load Pod TC objects: %w", err)
	}

	if err := verifySameKernelMap(
		sharedPodIDs,
		objs.TcPodIDs,
	); err != nil {
		objs.Close()
		return nil, fmt.Errorf(
			"verify Pod TC shared tc_podIDs map: %w",
			err,
		)
	}

	if err := ensureClsact(nlLink.Attrs().Index); err != nil {
		objs.Close()
		return nil, err
	}

	if err := deleteNamedTCBpfFilters(
		nlLink.Attrs().Index,
		netlink.HANDLE_MIN_EGRESS,
		"misokube_tc_egress",
	); err != nil {
		objs.Close()
		return nil, fmt.Errorf("remove legacy Pod TC egress filter: %w", err)
	}

	ingressFilter := newTCBpfFilter(
		nlLink.Attrs().Index,
		netlink.HANDLE_MIN_INGRESS,
		objs.TcFirewallIngress.FD(),
		"misokube_tc_ingress",
	)
	if err := netlink.FilterReplace(ingressFilter); err != nil {
		objs.Close()
		return nil, fmt.Errorf("attach Pod TC ingress: %w", err)
	}

	return &TCFirewall{
		objs:          objs,
		ingressFilter: ingressFilter,
		iface:         ifaceName,
	}, nil
}

// NewNodeRouter loads and attaches the forwarding-only node router to ingress
// on the given VXLAN interface.
//
// No MIsoKube node-router egress program is attached. Any legacy MIsoKube node
// egress filter from an older daemon is removed during attach.
//
// The returned object owns only its ingress filter and BPF object handles. It
// deliberately leaves clsact in place on Close.
func NewNodeRouter(ifaceName string) (*NodeRouter, error) {
	return newNodeRouter(ifaceName, false)
}

// NewServiceNodeRouter verifies VXLAN replies using the selected Service datapath.
func NewServiceNodeRouter(ifaceName string) (*NodeRouter, error) {
	return newNodeRouter(ifaceName, true)
}

func newNodeRouter(ifaceName string, serviceReplies bool) (*NodeRouter, error) {
	tcLoadMu.Lock()
	defer tcLoadMu.Unlock()

	nlLink, err := netlink.LinkByName(ifaceName)
	if err != nil {
		return nil, fmt.Errorf("lookup netlink %q: %w", ifaceName, err)
	}

	var objs nodeRouterObjects

	sharedPodIDs, err := openOrCreateSharedTcPodIDsMap()
	if err != nil {
		return nil, err
	}
	defer sharedPodIDs.Close()

	opts := &ebpf.CollectionOptions{
		MapReplacements: map[string]*ebpf.Map{
			"tc_podIDs": sharedPodIDs,
		},
	}
	var peerVTEPs *ebpf.Map
	attached := false
	if serviceReplies {
		backends, err := addDNSBackendsReplacement(opts)
		if err != nil {
			return nil, err
		}
		defer backends.Close()
		identities, err := addDirectIdentitiesReplacement(opts)
		if err != nil {
			return nil, err
		}
		defer identities.Close()
		selectors, err := addServiceSelectorsReplacement(opts)
		if err != nil {
			return nil, err
		}
		defer selectors.Close()
		peerVTEPs, err = newPeerVTEPsMap()
		if err != nil {
			return nil, err
		}
		defer func() {
			if !attached {
				peerVTEPs.Close()
			}
		}()
		opts.MapReplacements[peerVTEPsName] = peerVTEPs
	}

	if serviceReplies && nativeServices.Load() {
		closeMaps, err := addNATMaps(opts)
		if err != nil {
			return nil, err
		}
		defer closeMaps()
	}

	if err := loadPreparedNodeRouterObjects(
		&objs,
		opts,
		serviceReplies,
	); err != nil {
		return nil, fmt.Errorf("load node router objects: %w", err)
	}

	// This open program's kernel ID is immutable. Keep the expected ID
	// and query the live TC filter on every attachment check.
	info, err := objs.TcNodeIngress.Info()
	if err != nil {
		objs.Close()
		return nil, fmt.Errorf("read node program info: %w", err)
	}
	ingressID, ok := info.ID()
	if !ok || ingressID == 0 {
		objs.Close()
		return nil, errors.New("kernel did not expose node program ID")
	}

	if err := verifySameKernelMap(
		sharedPodIDs,
		objs.TcPodIDs,
	); err != nil {
		objs.Close()
		return nil, fmt.Errorf(
			"verify node router shared tc_podIDs map: %w",
			err,
		)
	}

	if err := ensureClsact(nlLink.Attrs().Index); err != nil {
		objs.Close()
		return nil, err
	}

	if err := deleteNamedTCBpfFilters(
		nlLink.Attrs().Index,
		netlink.HANDLE_MIN_EGRESS,
		"misokube_node_egress",
	); err != nil {
		objs.Close()
		return nil, fmt.Errorf("remove legacy node TC egress filter: %w", err)
	}

	ingressFilter := newTCBpfFilter(
		nlLink.Attrs().Index,
		netlink.HANDLE_MIN_INGRESS,
		objs.TcNodeIngress.FD(),
		"misokube_node_ingress",
	)
	if err := netlink.FilterReplace(ingressFilter); err != nil {
		objs.Close()
		return nil, fmt.Errorf("attach node ingress: %w", err)
	}

	attached = true
	return &NodeRouter{
		objs:          objs,
		peerVTEPs:     peerVTEPs,
		ingressFilter: ingressFilter,
		ingressID:     ingressID,
		iface:         ifaceName,
	}, nil
}

func ensureClsact(linkIndex int) error {
	qdisc := &netlink.GenericQdisc{
		QdiscAttrs: netlink.QdiscAttrs{
			LinkIndex: linkIndex,
			Handle:    netlink.MakeHandle(0xffff, 0),
			Parent:    netlink.HANDLE_CLSACT,
		},
		QdiscType: "clsact",
	}

	if err := netlink.QdiscAdd(qdisc); err != nil &&
		!errors.Is(err, unix.EEXIST) &&
		!errors.Is(err, os.ErrExist) {
		return fmt.Errorf(
			"ensure clsact qdisc on ifindex %d: %w",
			linkIndex,
			err,
		)
	}

	return nil
}

func newTCBpfFilter(
	linkIndex int,
	parent uint32,
	programFD int,
	name string,
) *netlink.BpfFilter {
	return &netlink.BpfFilter{
		FilterAttrs: netlink.FilterAttrs{
			LinkIndex: linkIndex,
			Parent:    parent,
			Handle:    1,
			Protocol:  0x0003, // ETH_P_ALL
			Priority:  1,
		},
		Fd:           programFD,
		Name:         name,
		DirectAction: true,
	}
}

type tcFilterDeleter func(netlink.Filter) error

func deleteTCFilter(
	filter netlink.Filter,
	deleteFn tcFilterDeleter,
) error {
	if filter == nil {
		return nil
	}
	if deleteFn == nil {
		return fmt.Errorf("TC filter deleter is nil")
	}

	if err := deleteFn(filter); err != nil {
		// If the interface or filter disappeared first, the desired detached
		// state has already been reached.
		if errors.Is(err, unix.ENOENT) ||
			errors.Is(err, unix.ENODEV) ||
			errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}

	return nil
}

// deleteNamedTCBpfFilters removes MIsoKube filters left by older daemon versions.
// It makes the ingress-only attachment model effective across an in-place
// daemon upgrade without deleting shared clsact state.
func deleteNamedTCBpfFilters(
	linkIndex int,
	parent uint32,
	name string,
) error {
	nlLink, err := netlink.LinkByIndex(linkIndex)
	if err != nil {
		if errors.Is(err, unix.ENODEV) || errors.Is(err, unix.ENOENT) {
			return nil
		}
		return fmt.Errorf("lookup link %d: %w", linkIndex, err)
	}

	filters, err := netlink.FilterList(nlLink, parent)
	if err != nil {
		if errors.Is(err, unix.ENODEV) || errors.Is(err, unix.ENOENT) {
			return nil
		}
		return fmt.Errorf(
			"list TC filters on ifindex %d parent %#x: %w",
			linkIndex,
			parent,
			err,
		)
	}

	for _, filter := range filters {
		bpfFilter, ok := filter.(*netlink.BpfFilter)
		if !ok || bpfFilter.Name != name {
			continue
		}
		if err := deleteTCFilter(filter, netlink.FilterDel); err != nil {
			return fmt.Errorf("delete TC filter %q: %w", name, err)
		}
	}

	return nil
}

func wrapTCleanupError(operation string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", operation, err)
}

func ensureBPFFSMounted(path string) error {
	if path == "" {
		return fmt.Errorf("bpffs path is empty")
	}
	if err := os.MkdirAll(path, 0755); err != nil {
		return fmt.Errorf("create bpffs mount path %s: %w", path, err)
	}

	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return fmt.Errorf("statfs %s: %w", path, err)
	}
	if st.Type == unix.BPF_FS_MAGIC {
		return nil
	}

	if err := unix.Mount("bpf", path, "bpf", 0, ""); err != nil {
		if errors.Is(err, unix.EBUSY) {
			if err := unix.Statfs(path, &st); err == nil && st.Type == unix.BPF_FS_MAGIC {
				return nil
			}
		}
		return fmt.Errorf("%s is not bpffs (fstype=%#x) and mount failed: %w; ensure bpffs is mounted on the node or grant CAP_SYS_ADMIN", path, st.Type, err)
	}

	if err := unix.Statfs(path, &st); err != nil {
		return fmt.Errorf("statfs after mount %s: %w", path, err)
	}
	if st.Type != unix.BPF_FS_MAGIC {
		return fmt.Errorf("%s is mounted with unexpected fstype=%#x (expected bpffs)", path, st.Type)
	}
	return nil
}

// AddInterfaceTenantBinding stores a mapping from ifindex -> tenant name in
// the tc_iface_tenant BPF map. The tenant string is written as a
// null-terminated, zero-padded 64-byte value to match the C definition.
func (fw *TCFirewall) AddInterfaceTenantBinding(ifindex int, tenant string) error {
	_ = ifindex
	_ = tenant
	// tc_router relies on tenant+ifindex lookups in tc_podIDs instead of
	// interface->tenant map bindings, so this is intentionally a no-op.
	return nil
}

// RemoveInterfaceTenantBinding deletes the ifindex -> tenant mapping.
func (fw *TCFirewall) RemoveInterfaceTenantBinding(ifindex int) error {
	_ = ifindex
	// tc_router relies on tc_podIDs entries for routing/isolation decisions.
	return nil
}

// UpsertPodTenantVeth writes a pod destination mapping into tc_podIDs.
// Key: pod IPv4 destination address; value: tenant + host veth ifindex.
func WritePodTenantVeth(ip net.IP, tenant string, ifindex int) error {
	if ip == nil {
		return fmt.Errorf("pod ip is nil")
	}
	if tenant == "" {
		return fmt.Errorf("tenant is empty")
	}
	m, err := openTcPodIDsMap()
	if err != nil {
		return err
	}
	defer m.Close()

	key := ipToU32(ip)
	if key == 0 {
		return fmt.Errorf("invalid IPv4 pod ip %v", ip)
	}
	if len(tenant) > 63 {
		tenant = tenant[:63]
	}
	val := tcPodIDValue{}
	copy(val.Tenant[:], tenant)
	if ifindex <= 0 {
		val.VethIfindex = ^uint32(0)
	} else {
		val.VethIfindex = uint32(ifindex)
	}
	return m.Update(key, val, ebpf.UpdateAny)
}

// DeletePodTenantVeth removes a pod destination mapping from tc_podIDs.
func DeletePodTenantVeth(ip net.IP) error {
	if ip == nil {
		return fmt.Errorf("pod ip is nil")
	}
	m, err := openTcPodIDsMap()
	if err != nil {
		return err
	}
	defer m.Close()

	key := ipToU32(ip)
	if key == 0 {
		return fmt.Errorf("invalid IPv4 pod ip %v", ip)
	}
	if err := m.Delete(key); err != nil && !errors.Is(err, ebpf.ErrKeyNotExist) {
		return err
	}
	return nil
}

// ClearPodTenantVethMap removes all entries from the tc_podIDs map.
// Useful on daemon startup to avoid stale tenant mappings across restarts.
func ClearPodTenantVethMap() error {
	m, err := openTcPodIDsMap()
	if err != nil {
		return err
	}
	defer m.Close()

	it := m.Iterate()
	var key uint32
	var val tcPodIDValue
	for it.Next(&key, &val) {
		_ = m.Delete(key)
	}
	if err := it.Err(); err != nil {
		return err
	}
	return nil
}

func openTcPodIDsMap() (*ebpf.Map, error) {
	return openOrCreateSharedTcPodIDsMap()
}

// SetDefaultAction sets the default policy (allow/drop).
func (fw *TCFirewall) SetDefaultAction(action uint32, conntrackEnabled bool) error {
	key := uint32(0)
	flags := uint32(0)
	if conntrackEnabled {
		flags |= tcFlagConntrack
	}
	val := tcFirewallIfaceConfig{
		DefaultAction: action,
		Flags:         flags,
	}
	return fw.objs.TcIfaceCfg.Update(key, val, ebpf.UpdateAny)
}

// SetInterfaceActionByIndex sets a direct action for packets targeting ifindex.
func (fw *TCFirewall) SetInterfaceActionByIndex(ifindex int, action uint32) error {
	// Per-interface direct actions are currently not supported in the TC
	// firewall. This method is kept for API compatibility but is a no-op.
	if ifindex <= 0 {
		return fmt.Errorf("invalid ifindex %d", ifindex)
	}
	return nil
}

// SetInterfaceAction resolves ifaceName and sets a direct action for it.
func (fw *TCFirewall) SetInterfaceAction(ifaceName string, action uint32) error {
	iface, err := net.InterfaceByName(ifaceName)
	if err != nil {
		return fmt.Errorf("lookup interface %q: %w", ifaceName, err)
	}
	return fw.SetInterfaceActionByIndex(iface.Index, action)
}

// DeleteInterfaceActionByIndex removes ifindex -> action mapping.
func (fw *TCFirewall) DeleteInterfaceActionByIndex(ifindex int) error {
	// Per-interface direct actions are currently not supported; keep the
	// method for API compatibility but make it a no-op.
	if ifindex <= 0 {
		return fmt.Errorf("invalid ifindex %d", ifindex)
	}
	return nil
}

// GetIngressStats returns aggregated ingress packet statistics.
func (fw *TCFirewall) GetIngressStats() (*PktStats, error) {
	return getPercpuStats(fw.objs.TcStats, 0)
}

// GetEgressStats is retained for API compatibility. MIsoKube no longer attaches
// the TC egress program, so this counter normally remains zero.
func (fw *TCFirewall) GetEgressStats() (*PktStats, error) {
	return getPercpuStats(fw.objs.TcStats, 1)
}

// Close detaches the Pod TC ingress filter owned by this object and releases
// its BPF resources. The interface's clsact qdisc is intentionally preserved.
func (fw *TCFirewall) Close() error {
	if fw == nil {
		return nil
	}

	fw.closeOnce.Do(func() {
		fw.closeErr = errors.Join(
			wrapTCleanupError(
				"delete Pod TC ingress filter",
				deleteTCFilter(
					fw.ingressFilter,
					netlink.FilterDel,
				),
			),
			wrapTCleanupError(
				"close Pod TC objects",
				fw.objs.Close(),
			),
		)
	})

	return fw.closeErr
}

// CheckAttachment requires the kernel program behind this handle at the
// expected ingress hook. Filter name and position can survive replacement.
func (fw *NodeRouter) CheckAttachment(ifIndex int) error {
	want := fw.ingressFilter
	if want.LinkIndex != ifIndex {
		return fmt.Errorf("node program loaded on %d, want %d", want.LinkIndex, ifIndex)
	}
	id := fw.ingressID
	if id == 0 || fw.objs.TcNodeIngress.FD() < 0 {
		return errors.New("node program handle unavailable")
	}
	link, err := netlink.LinkByName(fw.iface)
	if err != nil {
		return err
	}
	if link.Attrs().Index != ifIndex {
		return fmt.Errorf("interface %s changed ifindex", fw.iface)
	}
	filters, err := netlink.FilterList(link, netlink.HANDLE_MIN_INGRESS)
	if err != nil {
		return fmt.Errorf("list node ingress filters: %w", err)
	}
	for _, filter := range filters {
		got, ok := filter.(*netlink.BpfFilter)
		if ok && got.Id == int(id) && got.DirectAction && got.LinkIndex == ifIndex &&
			got.Parent == want.Parent && got.Handle == want.Handle && got.Priority == want.Priority &&
			got.Protocol == want.Protocol && got.Name == want.Name {
			return nil
		}
	}
	return fmt.Errorf("node ingress program ID %d missing on %s (ifindex %d)", id, fw.iface, ifIndex)
}

// Release drops stale handles without touching a filter slot that might
// already belong to a replacement program or a different interface.
func (fw *NodeRouter) Release() error { return fw.close(false) }

// Close detaches the node-router ingress filter owned by this object and
// releases its BPF resources. The interface's clsact qdisc is intentionally
// preserved.
func (fw *NodeRouter) Close() error {
	return fw.close(true)
}

func (fw *NodeRouter) close(detach bool) error {
	if fw == nil {
		return nil
	}

	fw.closeOnce.Do(func() {
		var closePeers, detachErr error
		if detach {
			detachErr = deleteTCFilter(fw.ingressFilter, netlink.FilterDel)
		}
		if fw.peerVTEPs != nil {
			closePeers = fw.peerVTEPs.Close()
		}
		fw.closeErr = errors.Join(
			wrapTCleanupError("close peer VTEPs map", closePeers),
			wrapTCleanupError("delete node ingress filter", detachErr),
			wrapTCleanupError(
				"close node router objects",
				fw.objs.Close(),
			),
		)
	})

	return fw.closeErr
}

// ---- Shared helpers ----

// PktStats aggregates per-CPU packet counters.
type PktStats struct {
	RxPackets uint64
	RxBytes   uint64
	TxPackets uint64
	TxBytes   uint64
	Dropped   uint64
}

func ipToU32(ip net.IP) uint32 {
	if ip == nil {
		return 0
	}
	ip = ip.To4()
	if ip == nil {
		return 0
	}
	// Use NativeEndian so the uint32 serializes to the same raw bytes
	// that the BPF program reads from iph->saddr / iph->daddr.
	return binary.NativeEndian.Uint32(ip)
}

func u32ToIP(v uint32) net.IP {
	buf := make([]byte, 4)
	binary.NativeEndian.PutUint32(buf, v)
	return net.IPv4(buf[0], buf[1], buf[2], buf[3])
}

func getPercpuStats(m *ebpf.Map, key uint32) (*PktStats, error) {
	var values []tcFirewallPktStats
	if err := m.Lookup(key, &values); err != nil {
		return nil, fmt.Errorf("lookup stats: %w", err)
	}

	agg := &PktStats{}
	for _, v := range values {
		agg.RxPackets += v.RxPackets
		agg.RxBytes += v.RxBytes
		agg.TxPackets += v.TxPackets
		agg.TxBytes += v.TxBytes
		agg.Dropped += v.Dropped
	}
	return agg, nil
}
