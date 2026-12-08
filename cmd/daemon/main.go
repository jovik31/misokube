package main

import (
	"context"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github/misokube/pkg/ebpf/loader"
	"k8s.io/klog/v2"
)

func signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(
		context.Background(),
		os.Interrupt,
		syscall.SIGTERM,
	)
}

func main() {
	klog.InitFlags(nil)
	cfg := parseConfig()
	if cfg.checkReady {
		connection, err := net.DialTimeout("unix", cfg.socketPath, time.Second)
		if err != nil {
			klog.ErrorS(err, "CNI request socket is unavailable")
			os.Exit(1)
		}
		connection.Close()
		if err := loader.CheckDirectIdentities(); err != nil {
			klog.ErrorS(err, "node policy readiness check failed")
			os.Exit(1)
		}
		return
	}

	ctx, stop := signalContext()
	defer stop()

	logger := klog.FromContext(ctx).WithName("daemon")

	if err := run(ctx, cfg, logger); err != nil {
		logger.Error(err, "failed to run daemon")
		klog.Flush()
		os.Exit(1)
	}

	klog.Flush()
}
