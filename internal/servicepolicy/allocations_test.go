package servicepolicy

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func fixtureIPAddress(service *corev1.Service) *networkingv1.IPAddress {
	return &networkingv1.IPAddress{
		ObjectMeta: metav1.ObjectMeta{Name: service.Spec.ClusterIP, UID: "allocation"},
		Spec: networkingv1.IPAddressSpec{ParentRef: &networkingv1.ParentReference{
			Resource: "services", Namespace: service.Namespace, Name: service.Name,
		}},
	}
}

func TestBindAllocationsNeedsUniqueMatchingIPAddressInModernMode(t *testing.T) {
	f := newPolicyFixture()
	service := f.service
	address := fixtureIPAddress(service)
	wrongParent := address.DeepCopy()
	wrongParent.Spec.ParentRef.Namespace = "red"
	deleting := address.DeepCopy()
	now := metav1.Now()
	deleting.DeletionTimestamp = &now
	duplicate := address.DeepCopy()
	duplicate.UID = "another-allocation"
	for _, test := range []struct {
		name      string
		addresses []*networkingv1.IPAddress
	}{
		{name: "missing allocation"},
		{name: "wrong parent", addresses: []*networkingv1.IPAddress{wrongParent}},
		{name: "being deleted", addresses: []*networkingv1.IPAddress{deleting}},
		{name: "duplicated allocation", addresses: []*networkingv1.IPAddress{address, duplicate}},
	} {
		t.Run(test.name, func(t *testing.T) {
			servicesByIP, _, _ := indexServices([]*corev1.Service{service})
			tenantsByName, _ := indexOwnership(f.tenants, nil)
			if got := bindAllocations(f.compile(), servicesByIP, tenantsByName, indexAddressAllocations(test.addresses)); len(got) != 0 {
				t.Fatalf("granted Service access with unverified IPAddress allocation: %+v", got)
			}
		})
	}
}
