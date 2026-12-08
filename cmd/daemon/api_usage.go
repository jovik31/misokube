package main

import (
	"context"
	"net/http"
	"sync/atomic"
	"time"

	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"
)

func logAPIUsage(ctx context.Context, cfg *rest.Config, node string, logger klog.Logger) {
	// client-go builds transports independently for its typed clientsets.
	// Share the counters so the report covers every NodeAgent client.
	var attempts, failures atomic.Uint64
	cfg.Wrap(func(base http.RoundTripper) http.RoundTripper {
		return countAPIRequests{base, &attempts, &failures}
	})
	go func() {
		const interval = time.Minute
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		start := time.Now()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				logger.Info("Kubernetes API usage", "node", node, "window", now.Sub(start),
					"requests", attempts.Swap(0), "failedRequests", failures.Swap(0))
				start = now
			}
		}
	}()
}

type countAPIRequests struct {
	http.RoundTripper
	attempts *atomic.Uint64
	failures *atomic.Uint64
}

func (c countAPIRequests) RoundTrip(request *http.Request) (*http.Response, error) {
	c.attempts.Add(1)
	response, err := c.RoundTripper.RoundTrip(request)
	if err != nil || response.StatusCode >= http.StatusBadRequest {
		c.failures.Add(1)
	}
	return response, err
}
