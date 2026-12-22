package servicepolicy

import (
	"context"
	"testing"
	"time"

	tenantfake "github/misokube/pkg/generated/clientset/versioned/fake"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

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
