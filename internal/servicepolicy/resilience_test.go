package servicepolicy

import (
	"context"
	"errors"
	"net/netip"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github/misokube/pkg/ebpf/loader"
	"golang.org/x/sys/unix"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/klog/v2"
)

func testLeaseDeadline(t *testing.T) uint64 {
	t.Helper()
	var now unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &now); err != nil {
		t.Fatal(err)
	}
	return uint64(now.Nano()) + uint64(policyLease)
}

func newRecoveryWatcher(t *testing.T, guard policyGuard, read func(context.Context) (policyInputs, error)) *Watcher {
	t.Helper()
	w, err := newWatcher(klog.Background(), netip.MustParsePrefix("10.96.0.0/12"), read, nil,
		func() []LocalPod { return nil }, guard, func([]netip.Addr) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	w.proxy = true
	return w
}

func TestNativeLeaseStartsBeforeSnapshot(t *testing.T) {
	g, _ := proxyGuard(t)
	var latest, replaced, renewed, direct uint64
	g.selectBackends = func(_ loader.ServiceSnapshot, until uint64) error {
		replaced = until
		return nil
	}
	g.checkSelectors = func(until uint64) error {
		renewed = until
		return nil
	}
	w := newRecoveryWatcher(t, g, func(context.Context) (policyInputs, error) {
		latest = testLeaseDeadline(t)
		return policyInputs{}, nil
	})
	w.replaceDirect = func(_ map[netip.Addr]string, until uint64) error {
		direct = until
		return nil
	}
	for i, got := range []*uint64{&replaced, &renewed} {
		if err := w.reconcile(t.Context()); err != nil {
			t.Fatal(err)
		}
		if *got == 0 || *got > latest || *got != direct {
			t.Fatalf("publication %d: service %d, direct %d, latest %d", i, *got, direct, latest)
		}
	}
}

func TestLiveWhileRetryingAndStalled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var block atomic.Bool
		resume := make(chan struct{})
		g := &testPolicyGuard{replace: func(context.Context, Policy) error { return nil }}
		w := newRecoveryWatcher(t, g, func(context.Context) (policyInputs, error) {
			if block.Load() {
				<-resume
			}
			return policyInputs{}, errors.New("API unavailable")
		})
		if !w.Live() || w.AttachmentEpoch() != 0 {
			t.Fatal("incorrect startup health")
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- w.Run(ctx) }()
		time.Sleep(2 * policyLease)
		synctest.Wait()
		if !w.Live() || w.AttachmentEpoch() != 0 {
			t.Fatal("API outage must fence admission without restarting the agent")
		}
		block.Store(true)
		time.Sleep(refreshBatch + ProgressTimeout)
		synctest.Wait()
		if w.Live() {
			t.Fatal("stalled policy loop still live")
		}
		close(resume)
		synctest.Wait()
		if !w.Live() {
			t.Fatal("resumed policy loop failed liveness")
		}
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}

func TestNativeRefreshRetriesOnlyTransientSnapshots(t *testing.T) {
	for _, tc := range []struct {
		name           string
		fault          error
		retry, recover bool
	}{
		{"reset", classifySnapshotError(syscall.ECONNRESET), true, true},
		{"overloaded", classifySnapshotError(apierrors.NewTooManyRequests("busy", 1)), true, true},
		{"retry outside deadline", classifySnapshotError(apierrors.NewTooManyRequests("busy", 10)), false, false},
		{"unavailable twice", classifySnapshotError(apierrors.NewServiceUnavailable("busy")), true, false},
		{"unverified registration", classifySnapshotError(errors.New("worker changed")), false, false},
		{"forbidden", classifySnapshotError(apierrors.NewUnauthorized("denied")), false, false},
		{"attachment reconciliation", syscall.ECONNRESET, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var publications, reads, withdrawals int
				g := &testPolicyGuard{replace: func(_ context.Context, _ Policy) error {
					publications++
					return nil
				}}
				var w *Watcher
				var deadline time.Time
				w = newRecoveryWatcher(t, g, func(ctx context.Context) (policyInputs, error) {
					reads++
					switch reads {
					case 1:
						return policyInputs{}, nil
					case 2:
						deadline, _ = ctx.Deadline()
					case 3:
						end, _ := ctx.Deadline()
						if end != deadline || w.AttachmentEpoch() != 0 || withdrawals != 0 || publications != 1 || g.renewed != 0 {
							t.Fatal("retry must keep the original deadline and block ADD without publishing or renewing")
						}
						if tc.recover {
							return policyInputs{}, nil
						}
					}
					return policyInputs{}, tc.fault
				})
				w.heartbeat = testHeartbeat{prepare: func() error { return nil }, renew: func(time.Time) error { return nil }, withdraw: func() { withdrawals++ }}
				if err := w.reconcile(t.Context()); err != nil {
					t.Fatal(err)
				}
				before := w.AttachmentEpoch()
				err := w.reconcile(t.Context())
				if (reads == 3) != tc.retry || (err == nil) != tc.recover || before == 0 || w.AttachmentEpoch() == before {
					t.Fatalf("reads %d, epoch %d -> %d, error %v", reads, before, w.AttachmentEpoch(), err)
				}
				if tc.recover {
					if w.AttachmentEpoch() == 0 || g.renewed != 1 || withdrawals != 0 || publications != 1 {
						t.Fatal("failed to bridge transient read")
					}
				} else if w.AttachmentEpoch() != 0 || g.renewed != 0 || withdrawals != 1 || publications != 2 {
					t.Fatal("failed to withdraw on persistent or terminal error")
				}
			})
		})
	}
}

func TestNativeStateFailureRequiresRepeatedLocalFault(t *testing.T) {
	for _, persistent := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			var reads, withdrawals int
			g := &testPolicyGuard{renewErr: loader.ErrNativeServiceState}
			g.replace = func(_ context.Context, _ Policy) error {
				// First installation is healthy. Fail only the next full
				// publication in the persistent fault case.
				if reads == 3 && persistent && withdrawals == 1 {
					return loader.ErrNativeServiceState
				}
				return nil
			}
			w := newRecoveryWatcher(t, g, func(context.Context) (policyInputs, error) {
				reads++
				return policyInputs{}, nil
			})
			w.heartbeat = testHeartbeat{prepare: func() error { return nil }, renew: func(time.Time) error { return nil }, withdraw: func() { withdrawals++ }}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- w.Run(ctx) }()
			time.Sleep(refreshInterval + refreshBatch + time.Second)
			synctest.Wait()
			if reads != 3 {
				t.Fatalf("expected one retry after withdrawal, got %d reads", reads)
			}
			if persistent {
				select {
				case err := <-done:
					if !errors.Is(err, loader.ErrNativeServiceState) || withdrawals != 2 || w.AttachmentEpoch() != 0 {
						t.Fatalf("restart without fencing: %v, withdrawals %d", err, withdrawals)
					}
				default:
					t.Fatal("permanent hook loss did not stop the watcher")
				}
			} else {
				if w.AttachmentEpoch() == 0 || withdrawals != 1 {
					t.Fatal("failed to recover transient state loss")
				}
				cancel()
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
