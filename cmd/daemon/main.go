package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github/misokube/pkg/ebpf/loader"
	"github/misokube/pkg/transport/uds"
	"github/misokube/pkg/wire"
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
	if len(os.Args) == 2 && os.Args[1] == "--service-status" {
		// Read kernel state even if the agent or Kubernetes API is down.
		if err := loader.WriteServiceStatus(os.Stdout); err != nil {
			klog.ErrorS(err, "failed to read eBPF Service status")
			os.Exit(1)
		}
		return
	}
	cfg := parseConfig()
	if cfg.checkReady || cfg.checkLive {
		if cfg.checkReady && cfg.checkLive {
			klog.Error("choose only one of --check-ready and --check-live")
			os.Exit(1)
		}
		// Both probes query the running agent. Only STATUS requires the
		// policy deadline and pinned direct policy used for CNI admission.
		cmd := wire.CmdSTATUS
		if cfg.checkLive {
			cmd = wire.CmdLIVE
		}
		req := wire.Request{Cmd: cmd, TimeoutSeconds: 1}
		var response wire.Response
		if err := uds.NewClientJSON().Call(cfg.socketPath, time.Second, &req, &response); err != nil {
			klog.ErrorS(err, "local NodeAgent probe failed", "command", cmd)
			os.Exit(1)
		}
		if !response.OK {
			klog.ErrorS(nil, "local NodeAgent probe failed", "command", cmd, "reason", response.Message)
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
