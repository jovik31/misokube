package podwatcher

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github/misokube/internal/ebpfmanager"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/util/workqueue"
)

type boundedRemote struct {
	fakeRemoteDatapath
	failure error
	onSync  func()
}

func (d *boundedRemote) UpsertRemotePod(context.Context, ebpfmanager.RemotePod) error {
	return ebpfmanager.ErrEndpointCapacity
}
func (d *boundedRemote) ReconcileRemotePods(ctx context.Context, pods []ebpfmanager.RemotePod) error {
	if d.onSync != nil {
		d.onSync()
	}
	if d.failure != nil {
		return d.failure
	}
	return d.fakeRemoteDatapath.ReconcileRemotePods(ctx, pods)
}

func TestLocalWorkLiveTimesOnlyLocalEndpointAttempts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const limit = 15 * time.Second
		w, _ := testWatcher(t, testNode(t, "local"), nil, nil)
		d := &boundedRemote{failure: ebpfmanager.ErrEndpointCapacity}
		w.datapath = d
		d.onSync = func() {
			if !w.LocalWorkLive(limit) {
				t.Fatal("fresh local attempt inherited a stale timer")
			}
			time.Sleep(limit)
			if w.LocalWorkLive(limit) {
				t.Fatal("stalled endpoint sync should fail liveness")
			}
		}
		time.Sleep(time.Minute)
		if !w.LocalWorkLive(limit) || !errors.Is(w.reconcileAll(t.Context()), d.failure) {
			t.Fatal("informer wait or initial capacity failure")
		}
		time.Sleep(time.Minute)
		if !w.LocalWorkLive(limit) {
			t.Fatal("waiting for capacity counted as a stalled local operation")
		}
		d.failure = nil
		for range 2 {
			if err := w.reconcileAll(t.Context()); err != nil || !w.LocalWorkLive(limit) {
				t.Fatalf("endpoint sync did not recover: %v", err)
			}
		}
	})
}

func TestCapacityRetryChangesEpochOnlyOnRealOverflow(t *testing.T) {
	pod := testTenantPod("app", "web", "remote", "10.244.1.10", "tenant-a")
	w, _ := testWatcher(t, testNode(t, "local", "tenant-a"), []*corev1.Node{testNode(t, "remote", "tenant-a")}, []*corev1.Pod{pod})
	w.queue = workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]())
	defer w.queue.ShutDown()
	d := &boundedRemote{}
	w.datapath = d
	if w.Epoch() != 0 || w.reconcileAll(t.Context()) != nil || w.Epoch() == 0 {
		t.Fatal("initial sync did not establish epoch")
	}
	initial := w.Epoch()
	if err := w.reconcileKey(t.Context(), pod.Namespace+"/"+pod.Name); err != nil || w.queue.Len() != 1 {
		t.Fatalf("missing full retry: %v", err)
	}
	if !w.processNext(t.Context()) || w.Epoch() != initial || d.reconcileCalls != 2 {
		t.Fatal("retry should have recovered without interruption")
	}
	d.failure = ebpfmanager.ErrEndpointCapacity
	if err := w.reconcileAll(t.Context()); err == nil || w.Epoch() != 0 {
		t.Fatal("real overflow did not stop readiness")
	}
	d.failure = nil
	if err := w.reconcileAll(t.Context()); err != nil || w.Epoch() == 0 || w.Epoch() == initial {
		t.Fatal("recovery reused stale readiness")
	}
}

type retryQueue struct {
	workqueue.TypedRateLimitingInterface[string]
	key   string
	delay time.Duration
}

func (q *retryQueue) AddAfter(key string, delay time.Duration) {
	q.key, q.delay = key, delay
}

func TestFullSyncFailuresFenceAndRetryWithoutBackoff(t *testing.T) {
	w, _ := testWatcher(t, testNode(t, "local"), nil, nil)
	q := &retryQueue{TypedRateLimitingInterface: workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]())}
	defer q.ShutDown()
	d := &boundedRemote{}
	w.queue, w.datapath = q, d
	if err := w.reconcileAll(t.Context()); err != nil {
		t.Fatal(err)
	}
	before := w.Epoch()
	d.failure = errors.New("map write failed after stale delete")
	for range 24 {
		q.key, q.delay = "", 0
		q.Add(fullSyncKey)
		if !w.processNext(t.Context()) || w.Epoch() != 0 {
			t.Fatal("incomplete endpoint snapshot still eligible")
		}
		if q.key != fullSyncKey || q.delay <= 0 || q.delay > 5*time.Second {
			t.Fatalf("unexpected full retry %q after %s", q.key, q.delay)
		}
		d.failure = ebpfmanager.ErrEndpointCapacity
	}
	// No informer event is needed after a local DEL frees a slot.
	d.failure = nil
	q.Add(q.key)
	if !w.processNext(t.Context()) || w.Epoch() == 0 || w.Epoch() == before {
		t.Fatal("scheduled retry did not recover with a new epoch")
	}
}
