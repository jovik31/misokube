package servicepolicy

import (
	"context"
	"errors"
	"syscall"
	"testing"
	"time"

	tenantfake "github/misokube/pkg/generated/clientset/versioned/fake"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

func TestSnapshotRetryStopsAtAttachmentReconciliation(t *testing.T) {
	for _, step := range []string{"native list", "legacy list", "attachment"} {
		t.Run(step, func(t *testing.T) {
			client := kubefake.NewClientset()
			if step != "attachment" {
				client.PrependReactor("list", "services", func(ktesting.Action) (bool, runtime.Object, error) {
					return true, nil, syscall.ECONNRESET
				})
			}
			reconciled := false
			reader := SnapshotReader{
				Kubernetes: client, Tenants: tenantfake.NewSimpleClientset(), proxy: step != "legacy list",
				ReconcileAttachments: func(context.Context, time.Time, []*corev1.Pod, []*corev1.Namespace) error {
					reconciled = true
					return syscall.ECONNRESET
				},
			}
			_, err := reader.read(t.Context())
			var retry *retryableSnapshotRead
			if !errors.Is(err, syscall.ECONNRESET) || errors.As(err, &retry) != (step == "native list") ||
				reconciled != (step == "attachment") {
				t.Fatalf("unexpected retry decision: %v, reconciled %t", err, reconciled)
			}
		})
	}
}

func TestPartialPodListNeverReapsAttachments(t *testing.T) {
	remaining := int64(1)
	for _, meta := range []metav1.ListMeta{{Continue: "next"}, {RemainingItemCount: &remaining}} {
		client := kubefake.NewClientset()
		client.PrependReactor("list", "pods", func(ktesting.Action) (bool, runtime.Object, error) {
			return true, &corev1.PodList{ListMeta: meta}, nil
		})
		r := SnapshotReader{Kubernetes: client, Tenants: tenantfake.NewSimpleClientset(), ReconcileAttachments: func(context.Context, time.Time, []*corev1.Pod, []*corev1.Namespace) error {
			t.Fatal("partial snapshot reached attachment reaper")
			return nil
		}}
		if _, err := r.read(t.Context()); err == nil {
			t.Errorf("accepted partial page %+v", meta)
		}
	}
}

func TestProxyNodeAddressesRequireLiveRegistration(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker", UID: "current"}}
	node.Status.Addresses = []corev1.NodeAddress{
		{Type: corev1.NodeInternalIP, Address: "2001:db8::1"},
		{Type: corev1.NodeInternalIP, Address: "192.0.2.3"},
		{Type: corev1.NodeInternalIP, Address: "192.0.2.4"},
	}
	remote := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "peer", UID: "peer"}}
	remote.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "192.0.2.2"}}
	r := SnapshotReader{Kubernetes: kubefake.NewClientset(node, remote), Tenants: tenantfake.NewClientset(), NodeName: node.Name, NodeUID: "old", proxy: true}
	if _, err := r.read(t.Context()); err == nil {
		t.Fatal("old registration acquired NodePorts")
	}
	r.NodeUID = node.UID
	input, err := r.read(t.Context())
	if err != nil || input.nodeIP.String() != "192.0.2.3" || len(input.nodeIPs) != 3 || input.nodeIPs[0].String() != "192.0.2.2" {
		t.Fatalf("local IP %v, node IPs %v, err %v", input.nodeIP, input.nodeIPs, err)
	}
}
