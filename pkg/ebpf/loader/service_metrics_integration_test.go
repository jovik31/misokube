//go:build misokube_test_bpffs

package loader

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"strings"
	"testing"

	"github.com/cilium/ebpf"
	"golang.org/x/sys/unix"
)

func TestIntegrationServiceMetrics(t *testing.T) {
	if os.Getenv("MISOKUBE_EBPF_INTEGRATION") != "1" {
		t.Skip("requires isolated eBPF integration container")
	}
	if err := ensureBPFFSMounted(BPFFSRoot); err != nil {
		t.Fatal(err)
	}
	// Exercise the public readers on private pins. Other tests share the
	// same bpffs and may already have established their own identities.
	dir, err := os.MkdirTemp(BPFFSRoot, "metrics_")
	if err != nil {
		t.Fatal(err)
	}
	prior := activeSelectors.Swap(nil)
	t.Cleanup(func() {
		activeSelectors.Store(prior)
		os.Remove(dir)
	})
	m := make(map[string]*ebpf.Map)
	for _, p := range append([]*tcMapPin{&serviceSelectors, &serviceAffinity}, natPins...) {
		path, id := p.path, p.id.Swap(0)
		p.path = dir + "/" + p.spec.Name
		t.Cleanup(func() {
			os.Remove(p.path)
			p.path = path
			p.id.Store(id)
		})
		pinned, err := p.open(true)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { pinned.Close() })
		m[p.spec.Name] = pinned
	}
	s := nativeFixture()
	if err := ReplaceServiceSelectors(s.Frontends[:1], s.Members); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if err := readServicePin(ctx, "tc_svc_lease", func(ro *ebpf.Map) error {
		if err := ro.Put(uint32(0), uint64(1)); !errors.Is(err, unix.EPERM) {
			t.Fatalf("lease handle permits writes or unexpected error: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	limits := ServiceLimits{Flows: 50, Reservations: 100}
	putDirectValue(t, m["tc_svc_limits"], 0, limits)
	node := ServiceUsage{Flows: 101, Reservations: 202, FlowDrops: 303, ReservationDrops: 404}
	quota := m["tc_svc_quota"]
	if err := quota.Put([64]byte{}, node); err != nil {
		t.Fatal(err)
	}
	// Multiple full batches plus a partial final batch for both hash types.
	wantTenants := make(map[string]ServiceUsage)
	const entries = 519
	for i := range entries {
		name := fmt.Sprintf("tenant-%03d", i)
		id, _ := tcFirewallTenantConstants(name)
		item := ServiceUsage{Flows: uint64(i + 1), Reservations: uint64(i + 2), FlowDrops: 3, ReservationDrops: 4}
		wantTenants[name] = item
		if err := quota.Put(id, item); err != nil {
			t.Fatal(err)
		}
		key := statusTuple{Sport: uint16(12000 + i), Proto: unix.IPPROTO_UDP}
		if err := m["tc_svc_fwd"].Put(key, statusFlow{Path: uint32(ServicePod)}); err != nil {
			t.Fatal(err)
		}
	}
	cpus, err := ebpf.PossibleCPU()
	if err != nil {
		t.Fatal(err)
	}
	values := make([]uint64, cpus)
	values[0] = 100
	values[cpus-1] += 11
	putDirectValue(t, m["tc_svc_stats"], 1, values)
	putDirectValue(t, m["tc_svc_life"], 4, values)
	var now unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &now); err != nil {
		t.Fatal(err)
	}
	until := uint64(now.Nano()) + uint64(NativeServiceLease)
	putDirectValue(t, m["tc_svc_lease"], 0, until)
	stats, err := ReadServiceMetrics(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !stats.LeaseActive || stats.LeaseRemaining <= 0 || stats.LeaseRemaining > NativeServiceLease ||
		stats.TenantLimits != limits || stats.NodeQuota != node || !maps.Equal(stats.TenantQuotas, wantTenants) ||
		stats.NodeLimits != (ServiceLimits{serviceNodeFlowLimit, serviceNodeReservationLimit}) ||
		stats.NodeReserve != (ServiceLimits{serviceNodeInfraFlowReserve, 2 * serviceNodeInfraFlowReserve}) ||
		stats.TenantReserve != (ServiceLimits{serviceInfraFlowReserve, serviceInfraReservationReserve}) {
		t.Fatalf("bad stats: lease %s, %d tenants, node %+v", stats.LeaseRemaining, len(stats.TenantQuotas), stats.NodeQuota)
	}
	if stats.Counters["drop_tenant_mismatch"] != 111 || stats.Counters["flow_expired"] != 111 || len(stats.Counters) != 19 {
		t.Fatalf("wrong per-CPU totals: %v", stats.Counters)
	}
	want := map[string]ServiceMapUsage{
		serviceSelectorsName: {2, selectorCapacity}, serviceAffinityName: {0, 65536},
		"tc_svc_fwd": {entries, 65536}, "tc_svc_rev": {0, 65536}, "tc_svc_return": {0, 65536},
		"tc_svc_ports": {0, 131072}, "tc_svc_charge": {0, 131072}, "tc_svc_quota": {entries + 1, 131072},
	}
	if got, err := ReadServiceMapUsage(ctx); err != nil || !maps.Equal(got, want) {
		t.Fatalf("unexpected capacity sample %v (%v)", got, err)
	}
	// A standalone process has no publication record. Reopening the
	// inner map by ID can require CAP_SYS_ADMIN, which the regular test
	// container omits. The daemon path above always works without it.
	current := activeSelectors.Swap(nil)
	standalone, err := ReadServiceMapUsage(ctx)
	activeSelectors.Store(current)
	if errors.Is(err, unix.EPERM) {
		t.Log("standalone selector lookup requires additional kernel privileges")
		if len(standalone) != len(want)-1 || standalone[serviceSelectorsName].MaxEntries != 0 {
			t.Fatalf("unexpected standalone permissions failure: %v (%v)", standalone, err)
		}
	} else {
		if err != nil || !maps.Equal(standalone, want) {
			t.Fatalf("standalone capacity sample %v (%v)", standalone, err)
		}
		var output bytes.Buffer
		if err := WriteServiceStatus(&output); err != nil {
			t.Fatal(err)
		}
		var status serviceStatus
		if err := json.Unmarshal(output.Bytes(), &status); err != nil || !status.LeaseActive ||
			len(status.Flows) != entries || len(status.TenantQuotas) != entries ||
			status.NodeQuota.serviceTenantUsage != node || !maps.Equal(stats.Counters, status.Counters) {
			t.Fatalf("inconsistent --service-status and metrics samples: %v", err)
		}
		t.Log("standalone JSON matches the metrics sample")
	}
	var expires uint64
	if err := m["tc_svc_lease"].Lookup(uint32(0), &expires); err != nil || expires != until {
		t.Fatalf("metrics changed the published lease to %d (%v)", expires, err)
	}
	putDirectValue(t, m["tc_svc_lease"], 0, uint64(1))
	if got, err := ReadServiceMetrics(ctx); err != nil || got.LeaseActive || got.LeaseRemaining != 0 {
		t.Fatalf("expired lease reported %s remaining (%v)", got.LeaseRemaining, err)
	}

	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	_, err = scanServiceMap(cancelCtx, quota, func([64]byte, ServiceUsage) error {
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("multi-batch read ignored cancellation: %v", err)
	}
	// Delete each observed key through the writer as the read progresses.
	// A cursor tied to the last observed key could restart or abort here.
	if err := readServicePin(ctx, "tc_svc_fwd", func(ro *ebpf.Map) error {
		if n, err := scanServiceKeys[statusTuple, statusFlow](ctx, ro, nil); err != nil || n != entries {
			t.Fatalf("key-only fallback: %d (%v)", n, err)
		}
		n, err := scanServiceMap(ctx, ro, func(key statusTuple, _ statusFlow) error {
			return m["tc_svc_fwd"].Delete(key)
		})
		if err != nil || n != entries {
			t.Fatalf("LRU churn interrupted the sample: %d (%v)", n, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := ReplaceServiceSelectors([]ServiceFrontend{}, nil); err != nil {
		t.Fatal(err)
	}
	want["tc_svc_fwd"] = ServiceMapUsage{0, 65536}
	want[serviceSelectorsName] = ServiceMapUsage{0, selectorCapacity}
	if got, err := ReadServiceMapUsage(ctx); err != nil || !maps.Equal(got, want) {
		t.Fatalf("stale capacity sample after update %v (%v)", got, err)
	}

	// A replaced selector or missing LRU must leave other samples usable.
	if _, err := publishServiceSelectors(m[serviceSelectorsName], map[selectorKey]selectorValue{}); err != nil {
		t.Fatal(err)
	}
	if err := m["tc_svc_fwd"].Unpin(); err != nil {
		t.Fatal(err)
	}
	delete(want, serviceSelectorsName)
	delete(want, "tc_svc_fwd")
	if got, err := ReadServiceMapUsage(ctx); err == nil || !strings.Contains(err.Error(), "tc_svc_fwd") ||
		!strings.Contains(err.Error(), serviceSelectorsName) || !maps.Equal(got, want) {
		t.Fatalf("unexpected partial capacity sample %v (%v)", got, err)
	}
	if _, err := os.Stat(dir + "/tc_svc_fwd"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read recreated a missing pin: %v", err)
	}
	if _, err := ReadServiceMetrics(ctx); err != nil {
		t.Fatalf("lost LRU stopped core stats: %v", err)
	}
	bad := [64]byte{0xff}
	if err := quota.Put(bad, node); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadServiceMetrics(ctx); err == nil || !strings.Contains(err.Error(), "invalid tenant") {
		t.Fatalf("invalid UTF-8 sent to metric labels: %v", err)
	}
	if err := quota.Delete(bad); err != nil {
		t.Fatal(err)
	}
	if err := m["tc_svc_lease"].Unpin(); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadServiceMetrics(ctx); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing lease went unnoticed: %v", err)
	}
	other, err := ebpf.NewMap(serviceLease.spec)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if err := other.Pin(serviceLease.path); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadServiceMetrics(ctx); err == nil || !strings.Contains(err.Error(), "identity lost") {
		t.Fatalf("accepted replacement lease pin: %v", err)
	}
}
