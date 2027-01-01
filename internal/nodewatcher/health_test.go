package nodewatcher

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"testing"
	"time"

	"github/misokube/internal/noderouting"
	"github/misokube/pkg/tenantmeta"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
	"k8s.io/klog/v2"
)

type testRouting struct {
	local             noderouting.LocalNode
	checkErr, peerErr error
	ensures, repairs  int
	probes, audits    int
	auditErr          error
	onProbe           func()
	onRepair          func()
}

func (*testRouting) WatchLocal(ctx context.Context, notify func()) error { <-ctx.Done(); return nil }
func (r *testRouting) CheckAttachment() error {
	r.probes++
	if r.onProbe != nil {
		r.onProbe()
	}
	return r.checkErr
}
func (r *testRouting) CheckLocal() error {
	r.audits++
	return errors.Join(r.checkErr, r.auditErr)
}
func (r *testRouting) EnsureLocal(netip.Prefix, netip.Addr) (noderouting.LocalNode, error) {
	r.ensures++
	return r.local, nil
}
func (r *testRouting) ReconcileRemoteNodes(context.Context, []noderouting.RemoteNode) error {
	r.repairs++
	if r.onRepair != nil {
		r.onRepair()
	}
	return r.peerErr
}

func TestRoutingReadinessAcrossTunnelLoss(t *testing.T) {
	ctx := t.Context()
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "worker", UID: "one", ResourceVersion: "1"},
		Spec:       corev1.NodeSpec{PodCIDR: "10.244.1.0/24"},
		Status:     corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "172.18.0.2"}}},
	}
	client := fake.NewClientset(node)
	nodes := client.CoreV1().Nodes()
	informer := informers.NewSharedInformerFactory(client, 0).Core().V1().Nodes()
	r := &testRouting{local: noderouting.LocalNode{
		IfIndex: 17, VTEPIP: netip.MustParseAddr("10.244.1.1"),
		UnderlayIP: netip.MustParseAddr("172.18.0.2"), VTEPMAC: net.HardwareAddr{2, 0, 0, 0, 0, 1},
	}}
	w, err := New(klog.Background(), node.Name, node.UID, netip.MustParsePrefix(node.Spec.PodCIDR), informer.Informer(), informer.Lister(), nodes, r)
	if err != nil {
		t.Fatal(err)
	}
	defer w.queue.ShutDown()
	store := informer.Informer().GetStore()
	if err := store.Add(node); err != nil {
		t.Fatal(err)
	}
	step := func(ready bool) {
		t.Helper()
		w.queue.Add(fullSyncKey)
		if !w.processNext(ctx) {
			t.Fatal("routing worker stopped")
		}
		live, err := nodes.Get(ctx, node.Name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Update(live); err != nil {
			t.Fatal(err)
		}
		if got := live.Labels[tenantmeta.NodeVTEPReadyLabel] == "true"; got != ready || (w.Epoch() != 0) != ready {
			t.Fatalf("want ready=%t, VTEP published=%t epoch=%d", ready, got, w.Epoch())
		}
		if ready && live.Annotations[tenantmeta.NodeVTEPMACAnnotation] != r.local.VTEPMAC.String() {
			t.Fatal("published obsolete MAC")
		}
	}
	// A zero limit expires any active local timer, allowing the fake
	// datapath and API server to check exactly which calls are timed.
	if !w.LocalWorkLive(0) {
		t.Fatal("waiting for the Node informer counted as a local stall")
	}
	r.onRepair = func() {
		if !w.LocalWorkLive(time.Minute) || w.LocalWorkLive(0) {
			t.Fatal("expected timer during local routing reconciliation")
		}
	}
	client.PrependReactor("patch", "nodes", func(ktesting.Action) (bool, runtime.Object, error) {
		if !w.LocalWorkLive(0) {
			t.Fatal("Node API write counted as a local stall")
		}
		return false, nil, nil
	})
	step(true)
	if !w.LocalWorkLive(0) {
		t.Fatal("local timer survived routing publication")
	}
	initial := w.Epoch()
	audits, probes := r.audits, r.probes
	for range 3 {
		if w.Epoch() != initial {
			t.Fatal("healthy ADD observed a changed epoch")
		}
	}
	if r.probes != probes+3 || r.audits != audits {
		t.Fatal("ADD must verify the live attachment without walking the peer map")
	}
	step(true)
	if w.Epoch() != initial || r.ensures != 1 || r.audits != audits+2 {
		t.Fatal("healthy refresh must audit peers before and after repair without restarting routing")
	}
	r.checkErr = errors.New("TC gone")
	step(false)
	r.checkErr = nil
	r.local.IfIndex++
	r.local.VTEPMAC = net.HardwareAddr{2, 0, 0, 0, 0, 2}
	r.peerErr = errors.New("peer publication failed")
	step(false)
	r.peerErr = nil
	step(true)
	recovered := w.Epoch()
	if recovered == initial || r.repairs != 4 {
		t.Fatal("repair missed peer update or epoch transition")
	}
	r.checkErr = errors.New("filter removed at same index")
	if w.Epoch() != 0 {
		t.Fatal("probe accepted a missing filter")
	}
	r.checkErr = nil
	if w.Epoch() != 0 {
		t.Fatal("probe restored health without reconciliation")
	}
	step(true)
	if w.Epoch() == recovered {
		t.Fatal("brief filter loss did not interrupt the epoch")
	}
	beforeDrift := w.Epoch()
	repairs := r.repairs
	r.auditErr = errors.New("peer map drift")
	step(false)
	if r.repairs != repairs {
		t.Fatal("silently repaired peer drift before withdrawal")
	}
	r.auditErr = nil
	step(true)
	if w.Epoch() == beforeDrift {
		t.Fatal("old epoch survived peer drift")
	}
	expired := *w.health.Load()
	expired.checked = time.Now().Add(-maxCheckAge)
	w.health.Store(&expired)
	r.onProbe = func() {
		refreshed := expired
		refreshed.checked = time.Now()
		w.health.Store(&refreshed)
	}
	if w.Epoch() != expired.epoch {
		t.Fatal("delayed probe invalidated a fresh audit in the same epoch")
	}
	r.checkErr = errors.New("filter missing during refresh")
	if w.Epoch() != 0 || w.health.Load() != nil {
		t.Fatal("fresh audit masked a live attachment failure")
	}
	r.onProbe, r.checkErr = nil, nil
	w.health.Store(&expired)
	if w.Epoch() != 0 {
		t.Fatal("stale reconciliation allowed readiness")
	}
	step(true)
	replacement := node.DeepCopy()
	replacement.UID = "other"
	if err := store.Update(replacement); err != nil {
		t.Fatal(err)
	}
	before := len(client.Actions())
	w.queue.Add(fullSyncKey)
	if !w.processNext(ctx) || w.Epoch() != 0 || len(client.Actions()) != before {
		t.Fatal("stale worker updated a replacement Node")
	}
}
