package main

import (
	"context"
	"errors"
	"testing"

	"github/misokube/internal/nodeipam"
	"github/misokube/pkg/tenantmeta"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestRevokeInvalidBindings(t *testing.T) {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "app", Labels: map[string]string{
		tenantmeta.NamespaceManagedLabel: "true", tenantmeta.NamespaceTenantLabel: "blue",
	}}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns.Name, UID: "active"}}
	allocation := nodeipam.Allocation{PodUID: "active", TenantID: "blue"}
	check := func(wantRevoked bool) {
		t.Helper()
		calls := 0
		failure := errors.New("disable veth")
		err := revokeInvalidBindings(context.Background(), []nodeipam.Allocation{{PodUID: "other"}, allocation},
			func(_ context.Context, got nodeipam.Allocation) error {
				calls++
				if got != allocation {
					t.Fatalf("wrong attachment revoked: %+v", got)
				}
				return failure
			}, []*corev1.Pod{pod}, []*corev1.Namespace{ns})
		if wantRevoked && (calls != 1 || !errors.Is(err, failure)) || !wantRevoked && (calls != 0 || err != nil) {
			t.Fatalf("want revoked=%t, calls=%d err=%v", wantRevoked, calls, err)
		}
	}
	check(false)
	pod.Annotations = map[string]string{tenantmeta.PodTenantAnnotation: "blue"}
	check(true)
	pod.Annotations = nil
	ns.Labels[tenantmeta.NamespaceTenantLabel] = "red"
	check(true)
	ns.Labels[tenantmeta.NamespaceTenantLabel] = "blue"
	delete(ns.Labels, tenantmeta.NamespaceManagedLabel)
	check(true)
	ns.Labels[tenantmeta.NamespaceManagedLabel] = "true"
	ns.Status.Phase = corev1.NamespaceTerminating
	check(true)
}
