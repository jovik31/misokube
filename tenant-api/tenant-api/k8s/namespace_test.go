package k8s

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestCheckNamespaceRequiresOperatorRegistration(t *testing.T) {
	const namespace, tenant = "misokube-blue", "blue"
	for _, test := range []struct {
		name, label, registration, level string
		wantError                        bool
	}{
		{name: "baseline", label: tenant, registration: tenant, level: "baseline"},
		{name: "restricted", label: tenant, registration: tenant, level: "restricted"},
		{name: "unregistered", label: tenant, level: "baseline", wantError: true},
		{name: "another tenant", label: "red", registration: "red", level: "baseline", wantError: true},
		{name: "insufficient Pod Security", label: tenant, registration: tenant, level: "privileged", wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := fake.NewSimpleClientset(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
				Name: namespace, Labels: map[string]string{
					namespaceTenantLabel: test.label, podSecurityEnforce: test.level,
				},
				Annotations: map[string]string{vclusterAnnotation: test.registration},
			}})
			err := CheckNamespace(context.Background(), client, namespace, tenant)
			if (err != nil) != test.wantError {
				t.Fatalf("got error %v, want error %t", err, test.wantError)
			}
			if actions := client.Actions(); len(actions) != 1 || actions[0].GetVerb() != "get" {
				t.Fatalf("registration check made unexpected API calls: %v", actions)
			}
		})
	}
	if err := CheckNamespace(context.Background(), fake.NewSimpleClientset(), namespace, tenant); err == nil {
		t.Fatal("an absent namespace was accepted")
	}
}
