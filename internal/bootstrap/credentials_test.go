package bootstrap

import (
	"bytes"
	"context"
	"crypto/x509"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	core "k8s.io/client-go/kubernetes/typed/core/v1"
)

func secret(t *testing.T, client core.SecretInterface, name string) *v1.Secret {
	t.Helper()
	obj, err := client.Get(t.Context(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return obj
}

func TestManagedCredentials(t *testing.T) {
	ctx := t.Context()
	start := time.Now().Truncate(time.Second)
	cluster := fake.NewClientset()
	client := cluster.CoreV1().Secrets(Namespace)
	if err := Initialize(ctx, client, start, true); err != nil {
		t.Fatal(err)
	}
	ca := secret(t, client, issuerName)
	token := secret(t, client, authName)
	if len(token.Data["token"]) != 64 || bytes.ContainsAny(token.Data["token"], " \r\n") {
		t.Fatal("invalid token")
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca.Data["tls.crt"]) {
		t.Fatal("missing CA")
	}
	before := map[string]*v1.Secret{}
	for _, svc := range services {
		before[svc] = secret(t, client, svc+"-tls")
	}
	cluster.ClearActions()
	if err := Initialize(ctx, client, start.Add(time.Hour), false); err != nil {
		t.Fatal(err)
	}
	for _, a := range cluster.Actions() {
		if a.GetVerb() != "get" {
			t.Fatal("upgrade wrote unchanged credentials")
		}
	}
	cluster.ClearActions()
	later := start.Add(leafLifetime - renewBefore + time.Hour)
	if err := renew(ctx, client, later, false); err != nil {
		t.Fatal(err)
	}
	for _, a := range cluster.Actions() {
		if a.GetVerb() == "create" {
			t.Fatal("renewal required creation rights")
		}
		if named, ok := a.(interface{ GetName() string }); ok && named.GetName() == authName {
			t.Fatal("renewal read operator token")
		}
	}
	for _, svc := range services {
		next := secret(t, client, svc+"-tls")
		if len(next.Data) != 3 || !bytes.Equal(next.Data["ca.crt"], ca.Data["tls.crt"]) || bytes.Equal(next.Data["tls.key"], ca.Data["tls.key"]) {
			t.Fatal("invalid leaf contents")
		}
		if bytes.Equal(next.Data["tls.key"], before[svc].Data["tls.key"]) {
			t.Fatal("key not rotated")
		}
		pair, err := parsePair(next)
		if err != nil {
			t.Fatal(err)
		}
		_, err = pair.Leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: svc + "." + Namespace + ".svc", CurrentTime: start.Add(leafLifetime + time.Hour)})
		if err != nil {
			t.Fatal(err)
		}
	}
	if !bytes.Equal(token.Data["token"], secret(t, client, authName).Data["token"]) || !bytes.Equal(ca.Data["tls.key"], secret(t, client, issuerName).Data["tls.key"]) {
		t.Fatal("credential unexpectedly replaced")
	}
}

func TestRefuseCredentialAdoptionOrLoss(t *testing.T) {
	for _, name := range []string{issuerName, authName, "tenant-api-tls", "misokube-webhook-tls"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			now := time.Now()
			cluster := fake.NewClientset()
			client := cluster.CoreV1().Secrets(Namespace)
			if err := Initialize(ctx, client, now, true); err != nil {
				t.Fatal(err)
			}
			if err := Initialize(ctx, client, now, true); err == nil {
				t.Fatal("adopted existing installation")
			}
			obj := secret(t, client, name)
			obj.Labels = nil
			if _, err := client.Update(ctx, obj, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			if err := Initialize(ctx, client, now, false); err == nil {
				t.Fatal("accepted unmanaged credential")
			}
			if err := client.Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
			if err := Initialize(ctx, client, now, false); err == nil {
				t.Fatal("replaced lost secret on upgrade")
			}
		})
	}
}

func TestRejectIdentitySubstitution(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	client := fake.NewClientset().CoreV1().Secrets(Namespace)
	if err := Initialize(ctx, client, now, true); err != nil {
		t.Fatal(err)
	}
	obj := secret(t, client, "tenant-api-tls")
	obj.Data = secret(t, client, "misokube-webhook-tls").Data
	if _, err := client.Update(ctx, obj, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := renew(ctx, client, now, false); err == nil {
		t.Fatal("accepted the wrong service identity")
	}
}
