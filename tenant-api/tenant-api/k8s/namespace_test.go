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
		managed                          bool
		wantError                        bool
	}{
		{name: "baseline", managed: true, label: tenant, registration: tenant, level: "baseline"},
		{name: "restricted", managed: true, label: tenant, registration: tenant, level: "restricted"},
		{name: "missing managed marker", label: tenant, registration: tenant, level: "baseline", wantError: true},
		{name: "unregistered", managed: true, label: tenant, level: "baseline", wantError: true},
		{name: "another tenant", managed: true, label: "red", registration: "red", level: "baseline", wantError: true},
		{name: "insufficient Pod Security", managed: true, label: tenant, registration: tenant, level: "privileged", wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := fake.NewSimpleClientset(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
				Name: namespace, UID: "namespace-id", Labels: map[string]string{
					namespaceTenantLabel: test.label, namespaceManaged: boolLabel(test.managed), podSecurityEnforce: test.level,
				},
				Annotations: map[string]string{vclusterAnnotation: test.registration},
			}})
			_, err := registeredNamespace(context.Background(), client, namespace, tenant)
			if (err != nil) != test.wantError {
				t.Fatalf("got error %v, want error %t", err, test.wantError)
			}
			if actions := client.Actions(); len(actions) != 1 || actions[0].GetVerb() != "get" {
				t.Fatalf("registration check made unexpected API calls: %v", actions)
			}
		})
	}
	if _, err := registeredNamespace(context.Background(), fake.NewSimpleClientset(), namespace, tenant); err == nil {
		t.Fatal("an absent namespace was accepted")
	}
}

func boolLabel(value bool) string {
	if value {
		return "true"
	}
	return "false"
}
