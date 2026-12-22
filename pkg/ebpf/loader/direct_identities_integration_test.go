//go:build misokube_test_bpffs

package loader

import (
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Opening a BPF map by ID requires additional privileges on some kernels.
// Run only with test-ebpf.sh --direct-policy on a fresh private bpffs.
func TestDirectPolicyConcurrentRenewal(t *testing.T) {
	if os.Getenv("MISOKUBE_EBPF_INTEGRATION") != "1" {
		t.Skip("requires isolated eBPF integration container")
	}
	if err := ensureBPFFSMounted(BPFFSRoot); err != nil {
		t.Fatal(err)
	}
	var now unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &now); err != nil {
		t.Fatal(err)
	}
	deadline := uint64(now.Nano()) + uint64(time.Minute)
	if err := ReplaceDirectIdentities(nil, deadline); err != nil {
		t.Fatal(err)
	}
	if err := CheckDirectIdentities(); err != nil {
		t.Fatal(err)
	}

	var checks, failures atomic.Int64
	var readers sync.WaitGroup
	stop := make(chan struct{})
	for range 4 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if err := CheckDirectIdentities(); err != nil && failures.Add(1) == 1 {
					t.Errorf("valid renewal rejected: %v", err)
				}
				checks.Add(1)
			}
		}()
	}
	for range 150 {
		if err := ReplaceDirectIdentities(nil, deadline); err != nil {
			t.Errorf("renewal failed: %v", err)
			break
		}
	}
	close(stop)
	readers.Wait()
	t.Logf("%d concurrent checks, %d rejected", checks.Load(), failures.Load())
	if checks.Load() == 0 {
		t.Fatal("no concurrent reads")
	}
	for _, expired := range []uint64{uint64(now.Nano()), 0} {
		if err := ReplaceDirectIdentities(nil, expired); err != nil {
			t.Fatal(err)
		}
		if err := CheckDirectIdentities(); err == nil {
			t.Fatal("accepted expired or withdrawn direct policy")
		}
	}
}
