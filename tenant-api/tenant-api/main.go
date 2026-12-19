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
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS12},
	}
	log.Printf("Starting tenant API HTTPS listener on %s", address)
	if err := https.ListenAndServeTLS(filepath.Join(tlsDir, "tls.crt"), filepath.Join(tlsDir, "tls.key")); err != nil {
		log.Fatal(err)
	}
}
