package loader

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"
)

func TestServiceLeaseRemaining(t *testing.T) {
	for _, tc := range []struct {
		now, deadline uint64
		want          time.Duration
	}{
		{100, 0, 0},
		{100, 99, 0},
		{100, 100, 0},
		{100, 101, time.Nanosecond},
		{100, 100 + uint64(NativeServiceLease), NativeServiceLease},
		{100, math.MaxUint64, math.MaxInt64},
	} {
		if got := leaseRemaining(tc.now, tc.deadline); got != tc.want {
			t.Errorf("deadline %d at %d: got %s, want %s", tc.deadline, tc.now, got, tc.want)
		}
	}
}

func TestServiceMetricsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := ReadServiceMetrics(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("stats read accessed a pin after cancellation: %v", err)
	}
	if got, err := ReadServiceMapUsage(ctx); !errors.Is(err, context.Canceled) || len(got) != 0 {
		t.Fatalf("capacity read after cancellation returned %v (%v)", got, err)
	}
}

func TestMetricTenantName(t *testing.T) {
	for _, name := range []string{"blue", "münchen", strings.Repeat("x", 63)} {
		id, _ := tcFirewallTenantConstants(name)
		if got, err := metricTenantName(id); err != nil || got != name {
			t.Errorf("tenant %q became %q (%v)", name, got, err)
		}
	}
	for _, name := range []string{"", "\xff", "blue\x00red", strings.Repeat("x", 64)} {
		var id [64]byte
		copy(id[:], name)
		if _, err := metricTenantName(id); err == nil {
			t.Errorf("accepted malformed tenant %q", name)
		}
	}
}

func TestServiceQuotaStatusCompatibility(t *testing.T) {
	if binary.Size(ServiceLimits{}) != 8 || binary.Size(ServiceUsage{}) != 32 {
		t.Fatal("metrics changed pinned quota layouts")
	}
	entry := tenantQuotaStatus{ServiceLimits{1, 2}, ServiceUsage{3, 4, 5, 6}}
	b, err := json.Marshal(entry)
	const want = `{"flowLimit":1,"reservationLimit":2,"flows":3,"reservations":4,"flowDrops":5,"reservationDrops":6}`
	if err != nil || string(b) != want {
		t.Fatalf("changed --service-status quota fields: %s (%v)", b, err)
	}
}
