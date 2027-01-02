package loader

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"time"
	"unicode/utf8"

	"github.com/cilium/ebpf"
	"golang.org/x/sys/unix"
)

// ServiceMetrics contains node-local samples. The tenant and node counters
// come from independent map entries and can change during a read.
type ServiceMetrics struct {
	LeaseActive    bool
	LeaseRemaining time.Duration
	Counters       map[string]uint64
	TenantLimits   ServiceLimits
	TenantQuotas   map[string]ServiceUsage
	TenantReserve  ServiceLimits
	NodeLimits     ServiceLimits
	NodeQuota      ServiceUsage
	NodeReserve    ServiceLimits
}

// ServiceMapUsage estimates hash map occupancy during a bounded walk.
type ServiceMapUsage struct {
	Entries    uint32
	MaxEntries uint32
}

// ReadServiceMetrics samples the lease, packet and lifecycle counters and
// admission budgets. It does not enumerate individual connections.
func ReadServiceMetrics(ctx context.Context) (ServiceMetrics, error) {
	s := serviceStatus{Counters: make(map[string]uint64)}
	var metrics ServiceMetrics
	for _, read := range []struct {
		name string
		fn   func(*ebpf.Map) error
	}{
		{"tc_svc_stats", s.readCounters},
		{"tc_svc_life", s.readLifecycle},
		{"tc_svc_limits", s.readLimits},
		{"tc_svc_quota", func(m *ebpf.Map) error { return metrics.readQuotas(ctx, m) }},
		// Read CLOCK_BOOTTIME after all potentially slow work.
		{"tc_svc_lease", func(m *ebpf.Map) error {
			remaining, err := readServiceLease(m)
			metrics.LeaseRemaining, metrics.LeaseActive = remaining, remaining > 0
			return err
		}},
	} {
		if err := readServicePin(ctx, read.name, read.fn); err != nil {
			return ServiceMetrics{}, err
		}
	}
	metrics.Counters, metrics.TenantLimits = s.Counters, s.TenantLimits
	return metrics, nil
}

func readServicePin(ctx context.Context, name string, read func(*ebpf.Map) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var pin *tcMapPin
	switch name {
	case serviceSelectorsName:
		pin = &serviceSelectors
	case serviceAffinityName:
		pin = &serviceAffinity
	default:
		for _, p := range natPins {
			if p.spec.Name == name {
				pin = p
				break
			}
		}
	}
	if pin == nil {
		return fmt.Errorf("unknown Service map %s", name)
	}
	m, err := ebpf.LoadPinnedMap(pin.path, &ebpf.LoadPinOptions{ReadOnly: true})
	if err != nil {
		return fmt.Errorf("open %s: %w", name, err)
	}
	defer m.Close()
	if _, err := pin.verify(m); err != nil {
		return err
	}
	if err := read(m); err != nil {
		return fmt.Errorf("read %s: %w", name, err)
	}
	return ctx.Err()
}

func readServiceLease(m *ebpf.Map) (time.Duration, error) {
	var expires uint64
	if err := m.Lookup(uint32(0), &expires); err != nil {
		return 0, err
	}
	var now unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &now); err != nil {
		return 0, err
	}
	return leaseRemaining(uint64(now.Nano()), expires), nil
}

func leaseRemaining(now, expires uint64) time.Duration {
	if expires <= now {
		return 0
	}
	return time.Duration(min(expires-now, math.MaxInt64))
}

func (s *ServiceMetrics) readQuotas(ctx context.Context, m *ebpf.Map) error {
	s.TenantQuotas = make(map[string]ServiceUsage)
	s.TenantReserve = ServiceLimits{Flows: serviceInfraFlowReserve, Reservations: serviceInfraReservationReserve}
	s.NodeReserve = ServiceLimits{Flows: serviceNodeInfraFlowReserve, Reservations: 2 * serviceNodeInfraFlowReserve}
	s.NodeLimits = ServiceLimits{Flows: serviceNodeFlowLimit, Reservations: serviceNodeReservationLimit}
	_, err := scanServiceMap(ctx, m, func(name [64]byte, usage ServiceUsage) error {
		if name == [64]byte{} {
			s.NodeQuota = usage
			return nil
		}
		tenant, err := metricTenantName(name)
		if err != nil {
			return err
		}
		s.TenantQuotas[tenant] = usage
		return nil
	})
	return err
}

// tc_podIDs reserves one terminating zero. Reject malformed identities
// before formatting a metric label or combining two distinct accounts.
func metricTenantName(key [64]byte) (string, error) {
	name := bytes.TrimRight(key[:], "\x00")
	if len(name) == 0 || len(name) == len(key) || bytes.IndexByte(name, 0) >= 0 || !utf8.Valid(name) {
		return "", errors.New("invalid tenant name in Service quota map")
	}
	return string(name), nil
}

// ReadServiceMapUsage counts the active inner selector and the capacity-
// limited Service hash maps. On error the result retains successful samples
// and omits failed maps. A lost pin must never appear as an empty map.
func ReadServiceMapUsage(ctx context.Context) (map[string]ServiceMapUsage, error) {
	usage := make(map[string]ServiceMapUsage)
	var errs []error
	for _, read := range []struct {
		name  string
		count func(context.Context, *ebpf.Map) (ServiceMapUsage, error)
	}{
		{serviceSelectorsName, countServiceSelectors},
		{"tc_svc_fwd", countServiceMap[statusTuple, statusFlow]},
		{"tc_svc_rev", countServiceMap[statusTuple, statusTuple]},
		{"tc_svc_return", countServiceMap[statusTuple, [16]byte]},
		{serviceAffinityName, countServiceMap[[24]byte, [24]byte]},
		{"tc_svc_ports", countServiceMap[statusTuple, serviceReservation]},
		{"tc_svc_charge", countServiceMap[statusTuple, serviceCharge]},
		{"tc_svc_quota", countServiceMap[[64]byte, ServiceUsage]},
	} {
		var sample ServiceMapUsage
		err := readServicePin(ctx, read.name, func(m *ebpf.Map) error {
			var err error
			sample, err = read.count(ctx, m)
			return err
		})
		if err != nil {
			errs = append(errs, err)
			if ctx.Err() != nil {
				break
			}
			continue
		}
		usage[read.name] = sample
	}
	return usage, errors.Join(errs...)
}

func countServiceMap[K, V any](ctx context.Context, m *ebpf.Map) (ServiceMapUsage, error) {
	count, err := scanServiceMap[K, V](ctx, m, nil)
	return ServiceMapUsage{Entries: count, MaxEntries: m.MaxEntries()}, err
}

func countServiceSelectors(ctx context.Context, outer *ebpf.Map) (ServiceMapUsage, error) {
	// Published selectors are immutable. Checking the live ID avoids a
	// full walk or reopening another process's map on every sample.
	before := activeSelectors.Load()
	if before != nil {
		var id ebpf.MapID
		if err := outer.Lookup(uint32(0), &id); err != nil {
			return ServiceMapUsage{}, err
		}
		if id == before.id {
			return ServiceMapUsage{before.entries, selectorCapacity}, nil
		}
		if after := activeSelectors.Load(); after != nil && id == after.id {
			return ServiceMapUsage{after.entries, selectorCapacity}, nil
		}
		return ServiceMapUsage{}, fmt.Errorf("unexpected active Service selector ID %d", id)
	}
	// A standalone reader has no local publication record. Hold a
	// reference to a single snapshot even if a swap happens mid-walk.
	var rows *ebpf.Map
	if err := outer.Lookup(uint32(0), &rows); err != nil {
		return ServiceMapUsage{}, err
	}
	defer rows.Close()
	if err := serviceSelectors.spec.InnerMap.Compatible(rows); err != nil {
		return ServiceMapUsage{}, err
	}
	return countServiceMap[selectorKey, selectorValue](ctx, rows)
}

// Hash batches advance a bucket cursor, avoiding per-key lookups that can
// promote LRU entries or restart a walk when the previous key disappears.
// The last batch may contain data and ErrKeyNotExist together. Concurrent
// insertions and evictions can move the estimate above capacity, so cap it.
func scanServiceMap[K, V any](ctx context.Context, m *ebpf.Map, visit func(K, V) error) (uint32, error) {
	const batch = 256
	keys, values := make([]K, batch), make([]V, batch)
	var cursor ebpf.MapBatchCursor
	var count uint32
	for count < m.MaxEntries() {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		n, err := m.BatchLookup(&cursor, keys, values, nil)
		if count == 0 && errors.Is(err, ebpf.ErrNotSupported) {
			// A standalone reader may be allowed to read pins but unable
			// to run the library's batch capability probe.
			return scanServiceKeys(ctx, m, visit)
		}
		if err != nil && !errors.Is(err, ebpf.ErrKeyNotExist) {
			return 0, err
		}
		if n < 0 || n > batch || (n == 0 && err == nil) {
			return 0, fmt.Errorf("invalid Service map batch size %d", n)
		}
		if visit != nil {
			for i := range n {
				if err := visit(keys[i], values[i]); err != nil {
					return 0, err
				}
			}
		}
		count += uint32(n)
		if err != nil {
			break
		}
	}
	return min(count, m.MaxEntries()), nil
}

// Keep the fallback bounded even if deletions restart a key walk. Only the
// non-LRU quota map needs values. All capacity reads use keys alone.
func scanServiceKeys[K, V any](ctx context.Context, m *ebpf.Map, visit func(K, V) error) (uint32, error) {
	var prev any
	var key K
	for i := range m.MaxEntries() {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if err := m.NextKey(prev, &key); errors.Is(err, ebpf.ErrKeyNotExist) {
			return i, nil
		} else if err != nil {
			return 0, err
		}
		prev = &key
		if visit != nil {
			var value V
			if err := m.Lookup(&key, &value); errors.Is(err, ebpf.ErrKeyNotExist) {
				continue
			} else if err != nil {
				return 0, err
			}
			if err := visit(key, value); err != nil {
				return 0, err
			}
		}
	}
	return m.MaxEntries(), nil
}
