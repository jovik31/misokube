package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"strings"
	"testing"
	"time"
)

func testCertificate(t *testing.T, key ed25519.PrivateKey, serial int64) (string, string) {
	t.Helper()
	cert := &x509.Certificate{SerialNumber: big.NewInt(serial), NotBefore: time.Unix(0, 0), NotAfter: time.Unix(100, 0)}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(parsed.RawSubjectPublicKeyInfo)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), hex.EncodeToString(sum[:])
}

func registration(kind, name, hook, bundle string) map[string]any {
	return map[string]any{
		"apiVersion": admissionAPI, "kind": kind, "metadata": map[string]string{"name": name},
		"webhooks": []any{map[string]any{"name": hook, "clientConfig": map[string]string{
			"caBundle": base64.StdEncoding.EncodeToString([]byte(bundle)),
		}}},
	}
}

func TestTrustSnapshot(t *testing.T) {
	_, original, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	_, independent, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	_, target := testCertificate(t, original, 1)
	renewed, _ := testCertificate(t, original, 2)
	fresh, _ := testCertificate(t, independent, 3)
	managed := func(bundle string) map[string]any {
		return registration(mutating, managedConfig, managedWebhook, bundle)
	}
	withOtherKey := registration(validating, "legacy", "other.example.org", fresh+renewed)
	for _, tt := range []struct {
		name  string
		items []any
		exit  int
		want  string
	}{
		{"current trust", []any{managed(fresh)}, 0, "CLEAR"},
		{"reissued key in another registration", []any{managed(fresh), withOtherKey}, 1, "MATCH ValidatingWebhookConfiguration/legacy"},
		{"match follows malformed certificate", []any{managed("-----BEGIN CERTIFICATE-----\ninvalid\n" + renewed)}, 1, "MATCH"},
		{"implicit trust plus known match", []any{managed(""), withOtherKey}, 1, "UNKNOWN"},
		{"implicit system trust", []any{managed("")}, 2, "UNKNOWN"},
		{"unparseable bundle", []any{managed("invalid")}, 2, "UNKNOWN"},
		{"missing managed webhook", []any{registration(mutating, managedConfig, "other.example.org", fresh)}, 2, "expected registration absent"},
		{"empty inventory", []any{}, 2, "expected registration absent"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			snapshot, err := json.Marshal(map[string]any{"apiVersion": "v1", "kind": "List", "items": tt.items})
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			if code := check(bytes.NewReader(snapshot), &out, target); code != tt.exit || !strings.Contains(out.String(), tt.want) {
				t.Errorf("exit %d, output %q", code, out.String())
			}
			if strings.Contains(out.String(), "BEGIN CERTIFICATE") || strings.Contains(out.String(), base64.StdEncoding.EncodeToString([]byte(fresh))) {
				t.Error("check printed certificate contents")
			}
		})
	}
}
