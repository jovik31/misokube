package policyhealth

import (
	"errors"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

func TestLeaseLifecycle(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker", UID: "first"}}
	leases := fake.NewClientset().CoordinationV1().Leases("platform")
	publisher := NewPublisher(leases, node)
	now := time.Now().Truncate(time.Microsecond)
	publish := func(at time.Time) *coordinationv1.Lease {
		t.Helper()
		if err := publisher.Renew(t.Context(), at); err != nil {
			t.Fatal(err)
		}
		lease, err := leases.Get(t.Context(), Name(node.UID), metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if !Fresh(lease, node, at) || !lease.Spec.RenewTime.Time.Equal(at) {
			t.Fatalf("invalid heartbeat: %+v", lease)
		}
		return lease
	}
	if err := publisher.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	pending, err := leases.Get(t.Context(), Name(node.UID), metav1.GetOptions{})
	if err != nil || Fresh(pending, node, now) {
		t.Fatalf("unpublished policy signaled readiness: %+v %v", pending, err)
	}
	lease := publish(now)
	if !Fresh(lease, node, now.Add(Duration-time.Millisecond)) ||
		Fresh(lease, node, now.Add(Duration)) || Fresh(lease, node, now.Add(-3*time.Second)) {
		t.Fatal("incorrect expiry or skew check")
	}
	replacement := node.DeepCopy()
	replacement.UID = "second"
	if Fresh(lease, replacement, now) {
		t.Fatal("replacement inherited heartbeat")
	}
	for name, change := range map[string]func(*coordinationv1.Lease){
		"label":    func(l *coordinationv1.Lease) { l.Labels = nil },
		"key":      func(l *coordinationv1.Lease) { l.Name = "foreign" },
		"owner":    func(l *coordinationv1.Lease) { l.OwnerReferences[0].UID = "other" },
		"holder":   func(l *coordinationv1.Lease) { l.Spec.HolderIdentity = nil },
		"renewal":  func(l *coordinationv1.Lease) { l.Spec.RenewTime = nil },
		"ttl":      func(l *coordinationv1.Lease) { *l.Spec.LeaseDurationSeconds = 999 },
		"deleting": func(l *coordinationv1.Lease) { l.DeletionTimestamp = &metav1.Time{Time: now} },
	} {
		t.Run(name, func(t *testing.T) {
			changed := lease.DeepCopy()
			change(changed)
			if Fresh(changed, node, now) {
				t.Fatal("accepted malformed heartbeat")
			}
		})
	}
	if err := publisher.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	current, err := leases.Get(t.Context(), Name(node.UID), metav1.GetOptions{})
	if err != nil || !Fresh(current, node, now) {
		t.Fatalf("normal refresh cleared heartbeat: %v", err)
	}
	publish(now.Add(time.Second))
	if err := publisher.Withdraw(t.Context()); err != nil {
		t.Fatal(err)
	}
	withdrawn, err := leases.Get(t.Context(), Name(node.UID), metav1.GetOptions{})
	if err != nil || Fresh(withdrawn, node, now) || withdrawn.Spec.RenewTime != nil {
		t.Fatalf("withdrawal left heartbeat fresh: %+v %v", withdrawn, err)
	}
	publisher = NewPublisher(leases, node)
	lease = publish(now.Add(2 * time.Second))
	lease.OwnerReferences[0].UID = "foreign"
	if _, err := leases.Update(t.Context(), lease, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	publisher = NewPublisher(leases, node)
	if err := publisher.Renew(t.Context(), now); err == nil {
		t.Fatal("overwrote a foreign lease")
	}
}

func TestHeartbeatRequiresWriteAccessAfterFailure(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker", UID: "original"}}
	client := fake.NewClientset()
	leases := client.CoordinationV1().Leases("platform")
	publisher := NewPublisher(leases, node)
	now := time.Now()
	if err := publisher.Renew(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	blocked := true
	failure := errors.New("write denied")
	client.PrependReactor("update", "leases", func(clienttesting.Action) (bool, runtime.Object, error) {
		if blocked {
			return true, nil, failure
		}
		return false, nil, nil
	})
	if err := publisher.Renew(t.Context(), now.Add(time.Second)); !errors.Is(err, failure) {
		t.Fatalf("unexpected renewal result: %v", err)
	}
	if err := publisher.Prepare(t.Context()); !errors.Is(err, failure) {
		t.Fatalf("publisher skipped write check after failed renewal: %v", err)
	}
	blocked = false
	if err := publisher.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	lease, err := leases.Get(t.Context(), Name(node.UID), metav1.GetOptions{})
	if err != nil || Fresh(lease, node, now) || lease.Spec.RenewTime != nil {
		t.Fatalf("write check advertised policy before publication: %+v %v", lease, err)
	}
}
