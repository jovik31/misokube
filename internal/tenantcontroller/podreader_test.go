package tenantcontroller

import (
	"context"
	"testing"

	"github/misokube/pkg/tenantmeta"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestKubePodReaderActiveTenantPodNodes(t *testing.T) {
	client := fake.NewClientset(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant-a-ns", Labels: map[string]string{
			tenantmeta.NamespaceManagedLabel: "true", tenantmeta.NamespaceTenantLabel: "tenant-a",
		}}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant-b-ns", Labels: map[string]string{
			tenantmeta.NamespaceManagedLabel: "true", tenantmeta.NamespaceTenantLabel: "tenant-b",
		}}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "unenrolled", Labels: map[string]string{
			tenantmeta.NamespaceTenantLabel: "tenant-a",
		}}},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "unmanaged", Namespace: "unenrolled"},
			Spec:       corev1.PodSpec{NodeName: "node-d"},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: "forged", Namespace: "tenant-a-ns",
				Labels: map[string]string{tenantmeta.PodTenantLabel: "tenant-a"},
			},
			Spec: corev1.PodSpec{NodeName: "node-e"},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "tenant-a-running",
				Namespace: "tenant-a-ns",
			},
			Spec: corev1.PodSpec{NodeName: "node-a"},
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
			},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "tenant-a-succeeded",
				Namespace: "tenant-a-ns",
			},
			Spec: corev1.PodSpec{NodeName: "node-b"},
			Status: corev1.PodStatus{
				Phase: corev1.PodSucceeded,
			},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "tenant-b-running",
				Namespace: "tenant-b-ns",
			},
			Spec: corev1.PodSpec{NodeName: "node-c"},
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
			},
		},
	)

	reader := newKubePodReader(client)

	nodes, err := reader.ActiveTenantPodNodes(context.Background(), "tenant-a")
	if err != nil {
		t.Fatal(err)
	}

	if len(nodes) != 1 {
		t.Fatalf("got %d active nodes, want 1", len(nodes))
	}
	if _, ok := nodes["node-a"]; !ok {
		t.Fatal("node-a missing from active tenant pod nodes")
	}
	if _, ok := nodes["node-b"]; ok {
		t.Fatal("terminal pod node must not be active")
	}
	if _, ok := nodes["node-c"]; ok {
		t.Fatal("different tenant node must not be returned")
	}
}

func TestKubePodReaderIgnoresUnscheduledPods(t *testing.T) {
	client := fake.NewClientset(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant-a-ns", Labels: map[string]string{
			tenantmeta.NamespaceManagedLabel: "true", tenantmeta.NamespaceTenantLabel: "tenant-a",
		}}},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pending",
				Namespace: "tenant-a-ns",
			},
			Status: corev1.PodStatus{Phase: corev1.PodPending},
		},
	)

	reader := newKubePodReader(client)
	nodes, err := reader.ActiveTenantPodNodes(context.Background(), "tenant-a")
	if err != nil {
		t.Fatal(err)
	}

	if len(nodes) != 0 {
		t.Fatalf("got %d active nodes, want 0", len(nodes))
	}
}
