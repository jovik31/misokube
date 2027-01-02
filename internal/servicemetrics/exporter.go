// Package servicemetrics exposes native Service telemetry on node loopback.
package servicemetrics

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github/misokube/internal/servicepolicy"
	"github/misokube/pkg/ebpf/loader"
	"k8s.io/klog/v2"
)

const (
	statsInterval = 5 * time.Second
	mapsInterval  = 30 * time.Second
)

// The writer replaces a complete sample, including the set of live tenant
// labels. An HTTP request never walks a kernel map or waits for the agent.
type sample struct {
	metrics     []prometheus.Metric
	started     time.Time
	duration    time.Duration
	lastSuccess time.Time
	leaseUntil  time.Time
	errors      uint64
	ok          bool
}

type Exporter struct {
	started              time.Time
	policy               func() servicepolicy.PolicyStats
	live                 func() bool
	handler              http.Handler
	stats, maps          atomic.Pointer[sample]
	gcSuccess, gcFailure atomic.Uint64
}

func New(node string, policy func() servicepolicy.PolicyStats, live func() bool) *Exporter {
	e := &Exporter{started: time.Now(), policy: policy, live: live}
	registry := prometheus.NewRegistry()
	prometheus.WrapRegistererWith(prometheus.Labels{"node": node}, registry).MustRegister(e)
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(registry, promhttp.HandlerOpts{MaxRequestsInFlight: 2, Timeout: 5 * time.Second}))
	e.handler = mux
	return e
}

// RecordGC counts the agent's regular flow collection passes, independently
// of the read-only metrics samplers.
func (e *Exporter) RecordGC(err error) {
	if err != nil {
		e.gcFailure.Add(1)
	} else {
		e.gcSuccess.Add(1)
	}
}

// Run isolates monitoring failures from policy publication. Bind only the
// host loopback address, including on nodes with public interfaces.
func (e *Exporter) Run(ctx context.Context, port uint16, logger klog.Logger) {
	if port == 0 {
		return
	}
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	for ctx.Err() == nil {
		listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", addr)
		if err == nil {
			logger.Info("Serving native Service metrics", "address", addr)
			err = e.serve(ctx, listener, logger)
		}
		if ctx.Err() != nil {
			return
		}
		logger.Error(err, "Service metrics listener unavailable, retrying in 30s", "address", addr)
		select {
		case <-ctx.Done():
			return
		case <-time.After(30 * time.Second):
		}
	}
}

func (e *Exporter) serve(ctx context.Context, listener net.Listener, logger klog.Logger) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	server := &http.Server{Handler: e.handler, ReadTimeout: 5 * time.Second, WriteTimeout: 10 * time.Second,
		IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10}
	stop := context.AfterFunc(ctx, func() { _ = server.Close() })
	defer stop()
	go poll(ctx, logger, "stats", &e.stats, statsInterval, 3*time.Second, readStats)
	go poll(ctx, logger, "maps", &e.maps, mapsInterval, 10*time.Second, readMaps)
	return server.Serve(listener)
}

type readSample func(context.Context, *sample) error

func poll(ctx context.Context, logger klog.Logger, name string, out *atomic.Pointer[sample], interval, timeout time.Duration, read readSample) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		prev := out.Load()
		s := &sample{started: time.Now()}
		if prev != nil {
			s.lastSuccess, s.errors = prev.lastSuccess, prev.errors
		}
		readCtx, cancel := context.WithTimeout(ctx, timeout)
		err := read(readCtx, s)
		if err == nil {
			err = readCtx.Err()
		}
		cancel()
		if ctx.Err() != nil {
			return
		}
		s.duration = time.Since(s.started)
		if err == nil {
			s.ok = true
			s.lastSuccess = s.started
		} else {
			s.errors++
			if errors.Is(err, context.DeadlineExceeded) {
				s.metrics = nil
			}
			if prev == nil || prev.ok {
				logger.Error(err, "Service metrics collection failed", "collector", name)
			}
		}
		out.Store(s)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func readStats(ctx context.Context, s *sample) error {
	data, err := loader.ReadServiceMetrics(ctx)
	if err != nil {
		return err
	}
	s.addStats(data)
	return nil
}

func readMaps(ctx context.Context, s *sample) error {
	usage, err := loader.ReadServiceMapUsage(ctx)
	// Individual capacity maps are independent. If one fails, publish only
	// current successful reads and set the aggregate health gauge to zero.
	for name, m := range usage {
		s.add(mapEntries, float64(m.Entries), name)
		s.add(mapCapacity, float64(m.MaxEntries), name)
	}
	return err
}
