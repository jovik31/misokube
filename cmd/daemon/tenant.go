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

// Persist bound identities before reinstalling surviving Pod veth programs.
// Old allocations for deleted Pods or unbound Namespaces retain their owner.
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
	byUID := make(map[string]*corev1.Pod, len(pods.Items))
	for i := range pods.Items {
		pod := &pods.Items[i]
		if !pod.Spec.HostNetwork {
			byUID[string(pod.UID)] = pod
		}
	}
	namespaces, err := client.CoreV1().Namespaces().List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	bindings := make(map[string]*corev1.Namespace, len(namespaces.Items))
	for i := range namespaces.Items {
		namespace := &namespaces.Items[i]
		bindings[namespace.Name] = namespace
	}
	for _, allocation := range allocations {
		pod := byUID[allocation.PodUID]
		if pod == nil {
			continue
		}
		namespace := bindings[pod.Namespace]
		if namespaceTerminating(namespace) {
			if err := network.Revoke(ctx, allocation); err != nil {
				return fmt.Errorf("revoke Pod %s/%s allocation: %w", pod.Namespace, pod.Name, err)
			}
			continue
		}
		if pod.DeletionTimestamp != nil {
			continue
		}
		tenant, err := tenantmeta.BoundTenant(namespace)
		if err != nil || tenant != allocation.TenantID {
			// An allocation is usable only while the live host Namespace still
			// carries the same trusted binding. Do not silently rebind stale state.
			if err := network.Revoke(ctx, allocation); err != nil {
				return fmt.Errorf("revoke stale Pod %s/%s allocation: %w", pod.Namespace, pod.Name, err)
			}
		}
	}
	return nil
}

func namespaceTerminating(namespace *corev1.Namespace) bool {
	return namespace == nil || namespace.DeletionTimestamp != nil ||
		namespace.Status.Phase == corev1.NamespaceTerminating
}

func revokeTerminatingNamespaces(ctx context.Context, ipam *nodeipam.Manager, network *podnetwork.Configurator,
	pods []*corev1.Pod, namespaces []*corev1.Namespace) error {
	bindings := make(map[string]*corev1.Namespace, len(namespaces))
	for _, namespace := range namespaces {
		bindings[namespace.Name] = namespace
	}
	terminating := make(map[string]*corev1.Pod)
	for _, pod := range pods {
		if namespaceTerminating(bindings[pod.Namespace]) {
			terminating[string(pod.UID)] = pod
		}
	}
	for _, allocation := range ipam.List() {
		if pod := terminating[allocation.PodUID]; pod != nil {
			if err := network.Revoke(ctx, allocation); err != nil {
				return fmt.Errorf("revoke Pod %s/%s allocation: %w", pod.Namespace, pod.Name, err)
			}
		}
	}
	return nil
}
