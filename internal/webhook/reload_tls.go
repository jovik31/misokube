package webhook

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// LoadServingTLS trusts the mounted issuer CA and accepts leaf rotation within
// that trust bundle without restarting the listener.
func LoadServingTLS(serviceName, namespace, directory string) (*tls.Config, []byte, error) {
	bundle, err := os.ReadFile(filepath.Join(directory, "ca.crt"))
	if err != nil {
		return nil, nil, fmt.Errorf("read webhook CA bundle: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(bundle) {
		return nil, nil, fmt.Errorf("webhook CA bundle has no valid certificates")
	}
	serverName := serviceName + "." + namespace + ".svc"
	load := func() (*tls.Certificate, error) {
		pair, err := tls.LoadX509KeyPair(filepath.Join(directory, "tls.crt"), filepath.Join(directory, "tls.key"))
		if err != nil {
			return nil, err
		}
		if pair.Leaf == nil {
			pair.Leaf, err = x509.ParseCertificate(pair.Certificate[0])
			if err != nil {
				return nil, err
			}
		}
		chain := x509.NewCertPool()
		for _, raw := range pair.Certificate[1:] {
			intermediate, err := x509.ParseCertificate(raw)
			if err != nil {
				return nil, err
			}
			chain.AddCert(intermediate)
		}
		_, err = pair.Leaf.Verify(x509.VerifyOptions{DNSName: serverName, Roots: roots, Intermediates: chain})
		if err != nil {
			return nil, err
		}
		return &pair, nil
	}
	current, err := load()
	if err != nil {
		return nil, nil, fmt.Errorf("load webhook certificate for %s: %w", serverName, err)
	}
	var mu sync.Mutex
	cfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			mu.Lock()
			defer mu.Unlock()
			next, err := load()
			if err == nil {
				current = next
			} else if !time.Now().Before(current.Leaf.NotAfter) {
				return nil, err
			}
			return current, nil
		},
	}
	return cfg, bundle, nil
}
