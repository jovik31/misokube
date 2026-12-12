package tenantcontroller

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github/misokube/internal/policyhealth"
	"github/misokube/pkg/tenantmeta"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	corelisters "k8s.io/client-go/listers/core/v1"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
)

func TestWorkerPolicyHealth(t *testing.T) {
	ctx := t.Context()
	node := readyNode("worker")
	node.UID = "original"
	tenantKey, err := tenantmeta.NodeTenantLabel("blue")
	if err != nil {
		t.Fatal(err)
	}
	node.Labels[tenantKey] = "true"
	other := corev1.Taint{Key: "test.example/load", Effect: corev1.TaintEffectPreferNoSchedule}
	node.Spec.Taints = []corev1.Taint{other}
	client := fake.NewSimpleClientset(node)
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	c := &Controller{kube: client, nodeLister: corelisters.NewNodeLister(indexer), logger: klog.Background()}
	outage := false
	client.PrependReactor("list", "leases", func(clienttesting.Action) (bool, runtime.Object, error) {
		if outage {
			return true, nil, errors.New("lease list unavailable")
		}
		return false, nil, nil
	})
	sweep := func(want bool) {
		t.Helper()
		if err := indexer.Update(node); err != nil {
			t.Fatal(err)
		}
		if err := c.reconcilePolicyHealth(ctx, "platform"); (err != nil) != outage {
			t.Fatalf("sweep: %v", err)
		}
		updated, err := client.CoreV1().Nodes().Get(ctx, node.Name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		node = updated
		value, present := node.Labels[tenantmeta.NodePolicyReadyLabel]
		if present != want || (want && value != "true") || node.Labels[tenantKey] != "true" {
			t.Fatalf("want ready=%t with retained assignment, got %v", want, node.Labels)
		}
		expected := []corev1.Taint{other}
		if !want {
			expected = append(expected, corev1.Taint{Key: tenantmeta.NodePolicyTaint, Value: "true", Effect: corev1.TaintEffectNoSchedule})
		}
		if !slices.Equal(node.Spec.Taints, expected) {
			t.Fatalf("want taints %v, got %v", expected, node.Spec.Taints)
		}
		if (len(scaleUpCandidates([]*corev1.Node{node}, "red")) == 1) != want {
			t.Fatalf("candidate eligibility differs from ready=%t", want)
		}
	}
	sweep(false)
	leases := client.CoordinationV1().Leases("platform")
	beat := policyhealth.NewPublisher(leases, node)
	if err := beat.Renew(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	sweep(true)
	client.ClearActions()
	sweep(true)
	for _, action := range client.Actions() {
		if action.GetVerb() == "patch" {
			t.Fatal("stable heartbeat caused redundant patch")
		}
	}
	outage = true
	sweep(false)
	outage = false
	sweep(true)
	if err := beat.Renew(ctx, time.Now().Add(-policyhealth.Duration)); err != nil {
		t.Fatal(err)
	}
	sweep(false)
	if err := beat.Renew(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	sweep(true)
	if err := client.CoreV1().Nodes().Delete(ctx, node.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	node.UID = "replacement"
	if _, err := client.CoreV1().Nodes().Create(ctx, node, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	sweep(false)
}

func TestPolicyTaintScope(t *testing.T) {
	node := &corev1.Node{}
	if participatingNode(node) {
		t.Fatal("foreign Node would be tainted")
	}
	node.Labels = map[string]string{tenantmeta.NodeTenantLabelPrefix + "blue": "true"}
	if !participatingNode(node) {
		t.Fatal("an assigned Node with missing VTEP readiness needs fencing")
	}
	existing := []corev1.Taint{{Key: "maintenance", Effect: corev1.TaintEffectNoSchedule}}
	fenced := policyTaints(existing, false)
	if len(fenced) != 2 || !slices.Equal(policyTaints(fenced, false), fenced) || !slices.Equal(policyTaints(fenced, true), existing) {
		t.Fatalf("policy taint did not preserve existing taints across retries: %v", fenced)
	}
}
