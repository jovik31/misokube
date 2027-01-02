package servicemetrics

import (
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github/misokube/pkg/ebpf/loader"
)

// Only the node, tenant names and fixed sets of resource, map, outcome and
// event names appear as labels. Never retain a series for an individual flow.
type family struct {
	desc *prometheus.Desc
	kind prometheus.ValueType
}

// These descriptors are constructed once at package initialization, including
// the tenant families that have no samples on an idle node.
var descriptors []*prometheus.Desc

func metric(name, help string, labels ...string) family {
	d := prometheus.NewDesc("misokube_service_"+name, help, labels, nil)
	descriptors = append(descriptors, d)
	kind := prometheus.GaugeValue
	if strings.HasSuffix(name, "_total") {
		kind = prometheus.CounterValue
	}
	return family{d, kind}
}

var (
	agentStart         = metric("agent_start_time_seconds", "Unix time when the agent initialized native monitoring.")
	agentLive          = metric("agent_live", "Whether local reconciliation passes the agent liveness check.")
	policySuccess      = metric("policy_last_success_timestamp_seconds", "Unix time of the last successful policy refresh, or zero before first publication.")
	refreshes          = metric("policy_refreshes_total", "Completed policy refresh attempts in this process.", "result")
	events             = metric("policy_events_total", "Policy recovery and withdrawal events in this process.", "event")
	gcRuns             = metric("gc_runs_total", "Flow garbage collection passes in this process.", "result")
	collected          = metric("collection_success", "Whether the latest sample is complete and fresh.", "collector")
	collectionTime     = metric("collection_last_success_timestamp_seconds", "Unix time of the last complete sample, or zero before first success.", "collector")
	collectionErrors   = metric("collection_errors_total", "Failed background sampling attempts in this process.", "collector")
	collectionDuration = metric("collection_duration_seconds", "Duration of the latest sampling attempt.", "collector")
	leaseActive        = metric("lease_active", "Whether the last observed native Service lease is still valid.")
	leaseRemaining     = metric("lease_remaining_seconds", "Estimated time remaining on the observed Service lease.")
	packets            = metric("packets_total", "Native packet decisions by outcome.", "outcome")
	lifecycle          = metric("lifecycle_total", "Events in the native translation lifecycle.", "event")
	mapEntries         = metric("map_entries", "Estimated entries in each native Service map during the latest scan.", "map")
	mapCapacity        = metric("map_capacity", "Maximum entries in each native Service map.", "map")
	tenantUsage        = metric("tenant_usage", "Active flows or active and retiring port reservations for a tenant.", "tenant", "resource")
	tenantLimit        = metric("tenant_limit", "Ordinary admission limit for a tenant.", "tenant", "resource")
	tenantReserve      = metric("tenant_reserve", "Additional verified infrastructure allowance for a tenant.", "tenant", "resource")
	tenantDrops        = metric("tenant_drops_total", "Packet denials at the tenant admission limit, including retries.", "tenant", "resource")
	nodeUsage          = metric("node_usage", "Combined tenant charges on the node, excluding host traffic.", "resource")
	nodeLimit          = metric("node_limit", "Ordinary admission limit across tenants on the node.", "resource")
	nodeReserve        = metric("node_reserve", "Additional verified infrastructure allowance across tenants on the node.", "resource")
	nodeDrops          = metric("node_drops_total", "Packet denials at the combined node admission limit, including retries.", "resource")
)

func (f family) value(v float64, labels ...string) prometheus.Metric {
	return prometheus.MustNewConstMetric(f.desc, f.kind, v, labels...)
}

func (s *sample) add(f family, v float64, labels ...string) {
	s.metrics = append(s.metrics, f.value(v, labels...))
}

func (s *sample) addStats(data loader.ServiceMetrics) {
	if data.LeaseActive && data.LeaseRemaining > 0 {
		// Subtract sampling time conservatively and keep counting down
		// between scrapes even when no further samples arrive.
		s.leaseUntil = s.started.Add(data.LeaseRemaining)
	}
	for name, value := range data.Counters {
		if strings.HasPrefix(name, "drop_") || strings.HasPrefix(name, "authorize_") {
			s.add(packets, float64(value), name)
		} else {
			s.add(lifecycle, float64(value), name)
		}
	}
	for tenant, q := range data.TenantQuotas {
		s.add(tenantUsage, float64(q.Flows), tenant, "flows")
		s.add(tenantUsage, float64(q.Reservations), tenant, "reservations")
		s.add(tenantLimit, float64(data.TenantLimits.Flows), tenant, "flows")
		s.add(tenantLimit, float64(data.TenantLimits.Reservations), tenant, "reservations")
		s.add(tenantReserve, float64(data.TenantReserve.Flows), tenant, "flows")
		s.add(tenantReserve, float64(data.TenantReserve.Reservations), tenant, "reservations")
		s.add(tenantDrops, float64(q.FlowDrops), tenant, "flows")
		s.add(tenantDrops, float64(q.ReservationDrops), tenant, "reservations")
	}
	s.add(nodeUsage, float64(data.NodeQuota.Flows), "flows")
	s.add(nodeUsage, float64(data.NodeQuota.Reservations), "reservations")
	s.add(nodeLimit, float64(data.NodeLimits.Flows), "flows")
	s.add(nodeLimit, float64(data.NodeLimits.Reservations), "reservations")
	s.add(nodeReserve, float64(data.NodeReserve.Flows), "flows")
	s.add(nodeReserve, float64(data.NodeReserve.Reservations), "reservations")
	s.add(nodeDrops, float64(data.NodeQuota.FlowDrops), "flows")
	s.add(nodeDrops, float64(data.NodeQuota.ReservationDrops), "reservations")
}

func (*Exporter) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range descriptors {
		ch <- d
	}
}

func timestamp(t time.Time) float64 {
	if t.IsZero() {
		return 0
	}
	return float64(t.UnixNano()) / 1e9
}

func (e *Exporter) Collect(ch chan<- prometheus.Metric) {
	p := e.policy()
	ch <- agentStart.value(timestamp(e.started))
	ch <- agentLive.value(boolValue(e.live()))
	ch <- policySuccess.value(timestamp(p.LastSuccess))
	ch <- refreshes.value(float64(p.Successes), "success")
	ch <- refreshes.value(float64(p.Failures), "error")
	ch <- events.value(float64(p.ReadRetries), "read_retry")
	ch <- events.value(float64(p.Withdrawals), "withdrawal")
	ch <- events.value(float64(p.WithdrawalErrors), "withdrawal_error")
	ch <- events.value(float64(p.Recoveries), "recovered")
	ch <- events.value(float64(p.StateErrors), "state_error")
	ch <- gcRuns.value(float64(e.gcSuccess.Load()), "success")
	ch <- gcRuns.value(float64(e.gcFailure.Load()), "error")
	collectSample(ch, "stats", e.stats.Load(), statsInterval)
	collectSample(ch, "maps", e.maps.Load(), mapsInterval)
}

func collectSample(ch chan<- prometheus.Metric, name string, s *sample, interval time.Duration) {
	if s == nil {
		s = &sample{}
	}
	fresh := time.Since(s.started) < 2*interval
	ch <- collected.value(boolValue(fresh && s.ok), name)
	ch <- collectionTime.value(timestamp(s.lastSuccess), name)
	ch <- collectionErrors.value(float64(s.errors), name)
	ch <- collectionDuration.value(s.duration.Seconds(), name)
	if !fresh {
		return
	}
	if name == "stats" && s.ok {
		remaining := max(0, time.Until(s.leaseUntil).Seconds())
		ch <- leaseActive.value(boolValue(remaining > 0))
		ch <- leaseRemaining.value(remaining)
	}
	for _, m := range s.metrics {
		ch <- m
	}
}

func boolValue(ok bool) float64 {
	if ok {
		return 1
	}
	return 0
}
