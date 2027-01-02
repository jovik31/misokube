package servicemetrics

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github/misokube/internal/servicepolicy"
	"github/misokube/pkg/ebpf/loader"
	"k8s.io/klog/v2"
)

func testExporter() *Exporter {
	return New("worker", func() servicepolicy.PolicyStats {
		return servicepolicy.PolicyStats{
			LastSuccess: time.Unix(123, 0), Successes: 7, Failures: 2, ReadRetries: 3,
			Withdrawals: 1, WithdrawalErrors: 1, Recoveries: 1, StateErrors: 2,
		}
	}, func() bool { return true })
}

func scrape(t *testing.T, e *Exporter, want ...string) string {
	t.Helper()
	r := httptest.NewRecorder()
	e.handler.ServeHTTP(r, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := r.Body.String()
	if r.Code != http.StatusOK {
		t.Fatalf("scrape returned %d: %s", r.Code, body)
	}
	for _, sample := range want {
		if !strings.Contains(body, "misokube_service_"+sample+"\n") {
			t.Errorf("missing sample: %s", sample)
		}
	}
	return body
}

func TestExporter(t *testing.T) {
	e := testExporter()
	for _, tc := range []struct {
		method, path string
		code         int
	}{
		{http.MethodGet, "/", http.StatusNotFound},
		{http.MethodGet, "/debug/pprof/", http.StatusNotFound},
		{http.MethodPost, "/metrics", http.StatusMethodNotAllowed},
	} {
		w := httptest.NewRecorder()
		e.handler.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
		if w.Code != tc.code {
			t.Errorf("%s %s returned %d, want %d", tc.method, tc.path, w.Code, tc.code)
		}
	}

	e.RecordGC(nil)
	e.RecordGC(errors.New("gc error"))
	s := &sample{started: time.Now(), ok: true}
	s.addStats(loader.ServiceMetrics{
		LeaseActive: true, LeaseRemaining: time.Minute,
		Counters:      map[string]uint64{"drop_lease": 4, "authorize_service_request": 5, "retired": 6},
		TenantQuotas:  map[string]loader.ServiceUsage{"blue": {Flows: 3, Reservations: 10, ReservationDrops: 2}},
		TenantLimits:  loader.ServiceLimits{Flows: 64, Reservations: 96},
		TenantReserve: loader.ServiceLimits{Flows: 8},
		NodeQuota:     loader.ServiceUsage{Flows: 8, Reservations: 15, FlowDrops: 3},
		NodeLimits:    loader.ServiceLimits{Flows: 128},
		NodeReserve:   loader.ServiceLimits{Reservations: 10},
	})
	e.stats.Store(s)
	body := scrape(t, e,
		`agent_live{node="worker"} 1`,
		`policy_last_success_timestamp_seconds{node="worker"} 123`,
		`policy_refreshes_total{node="worker",result="success"} 7`,
		`policy_events_total{event="withdrawal_error",node="worker"} 1`,
		`policy_events_total{event="recovered",node="worker"} 1`,
		`gc_runs_total{node="worker",result="error"} 1`,
		`gc_runs_total{node="worker",result="success"} 1`,
		`collection_success{collector="stats",node="worker"} 1`,
		`collection_success{collector="maps",node="worker"} 0`,
		`packets_total{node="worker",outcome="drop_lease"} 4`,
		`packets_total{node="worker",outcome="authorize_service_request"} 5`,
		`lifecycle_total{event="retired",node="worker"} 6`,
		`tenant_usage{node="worker",resource="flows",tenant="blue"} 3`,
		`tenant_limit{node="worker",resource="reservations",tenant="blue"} 96`,
		`tenant_reserve{node="worker",resource="flows",tenant="blue"} 8`,
		`tenant_drops_total{node="worker",resource="reservations",tenant="blue"} 2`,
		`node_usage{node="worker",resource="reservations"} 15`,
		`node_limit{node="worker",resource="flows"} 128`,
		`node_reserve{node="worker",resource="reservations"} 10`,
		`node_drops_total{node="worker",resource="flows"} 3`)
	for line := range strings.Lines(body) {
		if !strings.HasPrefix(line, "#") && !strings.HasPrefix(line, "misokube_service_") {
			t.Fatalf("unexpected series %s", line)
		}
	}
}

func TestLeaseCountdownAndStaleSamples(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := testExporter()
		if strings.Contains(scrape(t, e), "lease_active") {
			t.Fatal("unsampled lease reported")
		}
		s := &sample{started: time.Now(), ok: true}
		s.addStats(loader.ServiceMetrics{LeaseActive: true, LeaseRemaining: 3 * time.Second})
		e.stats.Store(s)
		m := &sample{started: time.Now(), ok: true}
		m.add(mapEntries, 8, "tc_svc_fwd")
		e.maps.Store(m)
		time.Sleep(time.Second)
		scrape(t, e, `lease_active{node="worker"} 1`, `lease_remaining_seconds{node="worker"} 2`)
		time.Sleep(2 * time.Second)
		scrape(t, e, `lease_active{node="worker"} 0`, `lease_remaining_seconds{node="worker"} 0`)
		time.Sleep(2 * statsInterval)
		body := scrape(t, e, `collection_success{collector="stats",node="worker"} 0`,
			`map_entries{map="tc_svc_fwd",node="worker"} 8`)
		if strings.Contains(body, "lease_active") || strings.Contains(body, "node_usage") {
			t.Error("stale stats leaked into scrape")
		}
		time.Sleep(2 * mapsInterval)
		if strings.Contains(scrape(t, e), "map_entries") {
			t.Error("stale map scan reported")
		}
	})
}

func TestScrapesReplaceTenantAccounts(t *testing.T) {
	e := testExporter()
	first := &sample{started: time.Now(), ok: true}
	first.addStats(loader.ServiceMetrics{TenantQuotas: map[string]loader.ServiceUsage{
		"old": {Flows: 4, FlowDrops: 2},
	}})
	e.stats.Store(first)
	scrape(t, e, `tenant_usage{node="worker",resource="flows",tenant="old"} 4`)

	// Each scrape should see one complete snapshot, including during GC
	// updates and a concurrent replacement of the set of tenant labels.
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 50 {
			e.RecordGC(nil)
			s := &sample{started: time.Now(), ok: true}
			s.addStats(loader.ServiceMetrics{TenantQuotas: map[string]loader.ServiceUsage{
				"new": {Flows: uint64(i)},
			}})
			e.stats.Store(s)
		}
	}()
	for range 10 {
		body := scrape(t, e)
		if strings.Count(body, `tenant="old"`)+strings.Count(body, `tenant="new"`) != 8 ||
			strings.Contains(body, `tenant="old"`) && strings.Contains(body, `tenant="new"`) {
			t.Error("mixed or incomplete tenant snapshots")
		}
	}
	<-done
	body := scrape(t, e, `gc_runs_total{node="worker",result="success"} 50`,
		`tenant_usage{node="worker",resource="flows",tenant="new"} 49`)
	if strings.Contains(body, `tenant="old"`) {
		t.Error("removed tenant is still reported")
	}
}

func TestPollPartialFailureTimeoutAndRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		e := testExporter()
		attempt := 0
		read := func(ctx context.Context, s *sample) error {
			attempt++
			switch attempt {
			case 1:
				s.add(mapEntries, 5, "first")
			case 2:
				s.add(mapEntries, 4, "second")
				return errors.New("missing first map")
			case 3:
				s.add(mapEntries, 3, "partial")
				<-ctx.Done()
				return ctx.Err()
			default:
				s.add(mapEntries, 2, "first")
			}
			return nil
		}
		go poll(ctx, klog.Background(), "maps", &e.maps, mapsInterval, time.Second, read)
		synctest.Wait()
		first := e.maps.Load()
		if first == nil || !first.ok || first.lastSuccess.IsZero() {
			t.Fatal("expected an immediate first sample")
		}
		time.Sleep(mapsInterval)
		synctest.Wait()
		body := scrape(t, e, `collection_success{collector="maps",node="worker"} 0`,
			`map_entries{map="second",node="worker"} 4`)
		if strings.Contains(body, `map="first"`) || e.maps.Load().lastSuccess != first.lastSuccess {
			t.Error("partial scan retained the failed map or changed success time")
		}
		time.Sleep(mapsInterval)
		synctest.Wait()
		// The third read is blocked. Scraping should still return the previous sample.
		scrape(t, e, `map_entries{map="second",node="worker"} 4`)
		time.Sleep(time.Second)
		synctest.Wait()
		if strings.Contains(scrape(t, e, `collection_errors_total{collector="maps",node="worker"} 2`), "map_entries") {
			t.Error("timed out scan retained samples")
		}
		time.Sleep(mapsInterval)
		synctest.Wait()
		scrape(t, e, `collection_success{collector="maps",node="worker"} 1`,
			`collection_errors_total{collector="maps",node="worker"} 2`, `map_entries{map="first",node="worker"} 2`)
		cancel()
		synctest.Wait()
		if attempt != 4 || !e.maps.Load().lastSuccess.After(first.lastSuccess) {
			t.Fatal("poller did not recover")
		}
	})
}
