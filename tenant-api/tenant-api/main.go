package main

import (
	"crypto/tls"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"tenant-api/server"
)

func main() {
	token := os.Getenv("TENANT_API_TOKEN")
	if token == "" {
		log.Fatal("TENANT_API_TOKEN must be set")
	}
	address := os.Getenv("TENANT_API_LISTEN_ADDRESS")
	if address == "" {
		address = "127.0.0.1:8080"
	}
	tlsDir := os.Getenv("TENANT_API_TLS_DIR")
	if tlsDir == "" {
		tlsDir = "/var/run/misokube/tenant-api-tls"
	}
	https := &http.Server{
		Addr:              address,
		Handler:           server.SetupRouter(token),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		IdleTimeout:       time.Minute,
		TLSConfig:         servingTLS(tlsDir),
	}
	if _, err := https.TLSConfig.GetCertificate(nil); err != nil {
		log.Fatalf("load tenant API serving certificate: %v", err)
	}
	log.Printf("Starting tenant API HTTPS listener on %s", address)
	if err := https.ListenAndServeTLS("", ""); err != nil {
		log.Fatal(err)
	}
}

// Kubelet replaces projected Secret files on renewal. Read the current
// pair at handshake time so the API does not require a rollout.
func servingTLS(dir string) *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			pair, err := tls.LoadX509KeyPair(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
			if err != nil {
				return nil, err
			}
			return &pair, nil
		},
	}
}
