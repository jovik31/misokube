// Package bootstrap implements the native Helm setup and leaf renewal paths.
package bootstrap

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"time"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	core "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/klog/v2"
)

const (
	Namespace    = "misokube-system"
	issuerName   = "misokube-serving-ca"
	authName     = "tenant-api-auth"
	managedLabel = "misokube.com/managed-credential"
	leafLifetime = 90 * 24 * time.Hour
	renewBefore  = 30 * 24 * time.Hour
)

var services = []string{"misokube-webhook", "tenant-api"}

func newSecret(name string) *v1.Secret {
	return &v1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: Namespace,
			Labels: map[string]string{managedLabel: "true"},
		},
		Type: v1.SecretTypeOpaque,
	}
}

// Each leaf receives a fresh key. No signing material is returned to Helm.
func issue(now time.Time, name string, issuer *tls.Certificate) (map[string][]byte, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, err
	}
	cert := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: name},
		NotBefore:    now.Add(-5 * time.Minute),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	parent := cert
	var key any = priv
	if issuer == nil {
		cert.IsCA = true
		cert.BasicConstraintsValid = true
		cert.MaxPathLenZero = true
		cert.KeyUsage |= x509.KeyUsageCertSign
		cert.NotAfter = now.AddDate(10, 0, 0)
	} else {
		parent, key = issuer.Leaf, issuer.PrivateKey
		cert.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		cert.DNSNames = []string{name, name + ".cluster.local"}
		cert.NotAfter = now.Add(leafLifetime)
		if parent.NotAfter.Before(cert.NotAfter) {
			return nil, errors.New("serving CA needs a planned trust rotation before issuing a new leaf")
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, parent, pub, key)
	if err != nil {
		return nil, err
	}
	encoded, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, err
	}
	return map[string][]byte{
		"tls.crt": pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		"tls.key": pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: encoded}),
	}, nil
}

func parsePair(s *v1.Secret) (*tls.Certificate, error) {
	pair, err := tls.X509KeyPair(s.Data["tls.crt"], s.Data["tls.key"])
	if err != nil {
		return nil, fmt.Errorf("invalid certificate pair in %s: %w", s.Name, err)
	}
	pair.Leaf, err = x509.ParseCertificate(pair.Certificate[0])
	return &pair, err
}

func managed(ctx context.Context, client core.SecretInterface, name string, allowNew bool) (*v1.Secret, error) {
	obj, err := client.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) && allowNew {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if obj.Labels[managedLabel] != "true" || obj.DeletionTimestamp != nil || len(obj.OwnerReferences) != 0 {
		return nil, fmt.Errorf("refusing to adopt Secret %s", name)
	}
	return obj, nil
}

// Initialize runs only in the temporary installation hook. Never recreate
// a missing credential on upgrade or mix operator and managed trust roots.
func Initialize(ctx context.Context, client core.SecretInterface, now time.Time, install bool) error {
	ca, err := managed(ctx, client, issuerName, install)
	if err != nil {
		return err
	}
	token, err := managed(ctx, client, authName, install)
	if err != nil {
		return err
	}
	if install && (ca != nil || token != nil) {
		return errors.New("refusing to adopt pre-existing credentials on a fresh install")
	}
	if token != nil {
		if _, err := hex.DecodeString(string(token.Data["token"])); err != nil || len(token.Data["token"]) != 64 {
			return errors.New("invalid managed operator credential")
		}
	}
	for _, svc := range services {
		leaf, err := managed(ctx, client, svc+"-tls", install)
		if err != nil {
			return err
		}
		if install && leaf != nil {
			return fmt.Errorf("refusing to adopt pre-existing %s certificate", svc)
		}
	}
	if ca == nil {
		ca = newSecret(issuerName)
		immutable := true
		ca.Immutable = &immutable
		ca.Data, err = issue(now, issuerName, nil)
		if err != nil {
			return err
		}
		if _, err = client.Create(ctx, ca, metav1.CreateOptions{}); err != nil {
			return err
		}
	}
	if err = renew(ctx, client, now, install); err != nil {
		return err
	}
	if token == nil {
		token = newSecret(authName)
		var raw [32]byte
		if _, err = rand.Read(raw[:]); err != nil {
			return err
		}
		token.Data = map[string][]byte{"token": []byte(hex.EncodeToString(raw[:]))}
		_, err = client.Create(ctx, token, metav1.CreateOptions{})
	}
	return err
}

func renew(ctx context.Context, client core.SecretInterface, now time.Time, install bool) error {
	ca, err := managed(ctx, client, issuerName, false)
	if err != nil {
		return err
	}
	issuer, err := parsePair(ca)
	if err != nil {
		return err
	}
	root := issuer.Leaf
	if ca.Immutable == nil || !*ca.Immutable || !root.IsCA || root.CheckSignatureFrom(root) != nil ||
		now.Before(root.NotBefore) || !now.Before(root.NotAfter) {
		return errors.New("invalid or expired MisoKube serving CA")
	}
	if root.NotAfter.Before(now.AddDate(0, 6, 0)) {
		klog.Warningf("MisoKube serving CA expires %s, plan trust rotation", root.NotAfter)
	}
	for _, svc := range services {
		name := svc + "-tls"
		dns := svc + "." + Namespace + ".svc"
		secret, err := managed(ctx, client, name, install)
		if err != nil {
			return err
		}
		create := secret == nil
		if create {
			secret = newSecret(name)
			secret.Type = v1.SecretTypeTLS
		} else {
			pair, err := parsePair(secret)
			if err != nil {
				return err
			}
			if !bytes.Equal(secret.Data["ca.crt"], ca.Data["tls.crt"]) || pair.Leaf.CheckSignatureFrom(root) != nil ||
				pair.Leaf.VerifyHostname(dns) != nil || pair.Leaf.IsCA || pair.Leaf.NotBefore.After(now) {
				return fmt.Errorf("untrusted serving certificate in %s", name)
			}
			if pair.Leaf.NotAfter.After(now.Add(renewBefore)) {
				continue
			}
		}
		secret.Data, err = issue(now, dns, issuer)
		if err != nil {
			return err
		}
		secret.Data["ca.crt"] = ca.Data["tls.crt"]
		if create {
			_, err = client.Create(ctx, secret, metav1.CreateOptions{})
		} else {
			_, err = client.Update(ctx, secret, metav1.UpdateOptions{})
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// RunRenewal runs under the orchestrator leader lease. Its Role has no
// permission to create Secrets, update the CA or read the bearer token.
func RunRenewal(ctx context.Context, client core.SecretInterface) {
	for ctx.Err() == nil {
		delay := 6 * time.Hour
		if err := renew(ctx, client, time.Now(), false); err != nil {
			klog.Errorf("serving certificate renewal failed: %v", err)
			delay = time.Minute
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}
