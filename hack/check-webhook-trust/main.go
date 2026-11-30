// Command check-webhook-trust inspects the public CA bundles in a kubectl JSON snapshot.
package main

import (
	"bytes"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
)

const (
	// SHA-256 of the historical webhook certificate's DER SubjectPublicKeyInfo.
	exposedSPKI    = "64431b7958067333b8d085baae6d8b93844761a9dc71df95f051183ef3be2468"
	mutating       = "MutatingWebhookConfiguration"
	validating     = "ValidatingWebhookConfiguration"
	admissionAPI   = "admissionregistration.k8s.io/v1"
	managedConfig  = "misokube-pod-admission"
	managedWebhook = "pods.misokube.com"
)

var identifier = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`)

type resource struct {
	APIVersion string
	Kind       string
	Metadata   struct{ Name string }
	Webhooks   []json.RawMessage
	Items      []json.RawMessage
}

type audit struct {
	out          io.Writer
	spki         string
	foundManaged bool
	matched      bool
	incomplete   bool
}

func (a *audit) unknown(scope, reason string) {
	fmt.Fprintln(a.out, "UNKNOWN", scope, reason)
	a.incomplete = true
}

func (a *audit) name(s string) string {
	if len(s) == 0 || len(s) > 253 || !identifier.MatchString(s) {
		a.unknown("resource or webhook", "missing or invalid name")
		return "<unnamed>"
	}
	return s
}

// Inspect certificate blocks independently so a malformed block cannot hide a
// match later in the same bundle. Never emit the contents of the input.
func inspectPEM(bundle []byte, spki string) (matched, incomplete bool) {
	marker := []byte("-----BEGIN CERTIFICATE-----")
	parts := bytes.Split(bundle, marker)
	incomplete = len(parts) == 1 || len(bytes.TrimSpace(parts[0])) != 0
	for _, part := range parts[1:] {
		block, rest := pem.Decode(bytes.Join([][]byte{marker, part}, nil))
		if block == nil || block.Type != "CERTIFICATE" {
			incomplete = true
			continue
		}
		if len(bytes.TrimSpace(rest)) != 0 {
			incomplete = true
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			incomplete = true
			continue
		}
		sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
		if hex.EncodeToString(sum[:]) == spki {
			matched = true
		}
	}
	return matched, incomplete
}

func (a *audit) inspect(r resource) {
	if (r.Kind != mutating && r.Kind != validating) || r.APIVersion != admissionAPI {
		a.unknown("input", "unsupported resource type")
		return
	}
	scope := r.Kind + "/" + a.name(r.Metadata.Name)
	if r.Webhooks == nil {
		a.unknown(scope, "webhooks missing")
	}
	for _, entry := range r.Webhooks {
		var hook struct {
			Name         string
			ClientConfig struct{ CABundle json.RawMessage }
		}
		if json.Unmarshal(entry, &hook) != nil {
			a.unknown(scope, "malformed webhook")
			continue
		}
		label := scope + " " + a.name(hook.Name)
		if r.Kind == mutating && r.Metadata.Name == managedConfig && hook.Name == managedWebhook {
			a.foundManaged = true
		}
		var encoded string
		raw := hook.ClientConfig.CABundle
		if len(raw) != 0 && json.Unmarshal(raw, &encoded) != nil {
			a.unknown(label, "invalid caBundle encoding")
			continue
		}
		if encoded == "" {
			a.unknown(label, "system trust requires separate inspection because the CA bundle is empty")
			continue
		}
		bundle, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			a.unknown(label, "invalid caBundle encoding")
			continue
		}
		match, incomplete := inspectPEM(bundle, a.spki)
		if match {
			fmt.Fprintln(a.out, "MATCH", label, "contains the exposed webhook public key")
			a.matched = true
		}
		if incomplete {
			a.unknown(label, "CA bundle could not be fully decoded")
		}
		if !match && !incomplete {
			fmt.Fprintln(a.out, "CLEAR", label, "no matching public key in explicit CA bundle")
		}
	}
}

func (a *audit) snapshot(root resource) {
	if root.Kind == mutating || root.Kind == validating {
		a.inspect(root)
		return
	}
	kind := strings.TrimSuffix(root.Kind, "List")
	switch {
	case root.Kind == "List" && root.APIVersion == "v1":
	case (root.Kind == mutating+"List" || root.Kind == validating+"List") && root.APIVersion == admissionAPI:
	default:
		a.unknown("input", "unsupported snapshot type")
		return
	}
	if root.Items == nil {
		a.unknown("input", "list items missing")
	}
	for _, entry := range root.Items {
		var r resource
		if json.Unmarshal(entry, &r) != nil {
			a.unknown("input", "malformed registration")
			continue
		}
		if kind != "" {
			if r.Kind == "" {
				r.Kind = kind
			}
			if r.APIVersion == "" {
				r.APIVersion = root.APIVersion
			}
			if r.Kind != kind {
				a.unknown("input", "resource kind conflicts with list kind")
			}
		}
		a.inspect(r)
	}
}

func check(in io.Reader, out io.Writer, spki string) int {
	data, err := io.ReadAll(in)
	var root resource
	if err != nil || json.Unmarshal(data, &root) != nil {
		fmt.Fprintln(out, "UNKNOWN input missing or invalid Kubernetes JSON")
		return 2
	}
	a := audit{out: out, spki: spki}
	a.snapshot(root)
	if !a.foundManaged {
		a.unknown(mutating+"/"+managedConfig+" "+managedWebhook, "expected registration absent from input")
	}
	if a.matched {
		return 1
	}
	if a.incomplete {
		return 2
	}
	fmt.Fprintln(out, "CLEAR all supplied webhook CA bundles checked")
	return 0
}

func main() {
	os.Exit(check(os.Stdin, os.Stdout, exposedSPKI))
}
