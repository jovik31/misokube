package main

import (
	"context"
	"fmt"

	"github/misokube/internal/nodeipam"
	"github/misokube/internal/podnetwork"
	"github/misokube/pkg/tenantmeta"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/kubernetes"
)

// Check surviving Pod identities before reinstalling their veth programs.
func reconcileAllocationTenants(ctx context.Context, client kubernetes.Interface, node string, ipam *nodeipam.Manager, network *podnetwork.Configurator) error {
	allocations := ipam.List()
	if len(allocations) == 0 {
		return nil
	}
	pods, err := client.CoreV1().Pods("").List(ctx, metav1.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("spec.nodeName", node).String(),
	})
	if err != nil {
		return err
	}
	namespaces, err := client.CoreV1().Namespaces().List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	local := make([]*corev1.Pod, 0, len(pods.Items))
	for i := range pods.Items {
		local = append(local, &pods.Items[i])
	}
	bindings := make([]*corev1.Namespace, 0, len(namespaces.Items))
	for i := range namespaces.Items {
		bindings = append(bindings, &namespaces.Items[i])
	}
	return revokeInvalidBindings(ctx, allocations, network.Revoke, local, bindings)
}

// Apply the same binding check at startup and on each policy refresh. Keep
// addresses reserved for CNI DEL and never rebind an attachment in place.
func revokeInvalidBindings(ctx context.Context, allocations []nodeipam.Allocation,
	revoke func(context.Context, nodeipam.Allocation) error,
	pods []*corev1.Pod, namespaces []*corev1.Namespace) error {
	bindings := make(map[string]*corev1.Namespace, len(namespaces))
	for _, ns := range namespaces {
		bindings[ns.Name] = ns
	}
	byUID := make(map[string]*corev1.Pod, len(pods))
	for _, pod := range pods {
		byUID[string(pod.UID)] = pod
	}
	for _, allocation := range allocations {
		pod := byUID[allocation.PodUID]
		if pod == nil {
			// A snapshot can predate a concurrent ADD. CNI DEL handles absent Pods.
			continue
		}
		ns := bindings[pod.Namespace]
		tenant, err := tenantmeta.TenantForPod(pod, ns)
		if err == nil && tenant == allocation.TenantID && ns.DeletionTimestamp == nil &&
			ns.Status.Phase != corev1.NamespaceTerminating && !pod.Spec.HostNetwork {
			continue
		}
		if err := revoke(ctx, allocation); err != nil {
			return fmt.Errorf("revoke stale Pod %s/%s allocation: %w", pod.Namespace, pod.Name, err)
		}
	}
	return nil
}
