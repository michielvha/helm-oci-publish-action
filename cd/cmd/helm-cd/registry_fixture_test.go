package main

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const registryImage = "docker.io/library/registry@sha256:6c5666b861f3505b116bb9aa9b25175e71210414bd010d92035ff64018f9457e" // 3.0.0

func testRegistry(t *testing.T) string {
	t.Helper()
	certificates := t.TempDir()
	cert := filepath.Join(certificates, "cert.pem")
	key := filepath.Join(certificates, "key.pem")
	ctx := t.Context()
	if _, err := command(ctx, nil, "", "openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1",
		"-subj", "/CN=localhost", "-addext", "subjectAltName=IP:127.0.0.1", "-keyout", key, "-out", cert); err != nil {
		t.Fatal(err)
	}
	// The Helm and ORAS child processes trust only the generated certificate for this test.
	t.Setenv("SSL_CERT_FILE", cert)
	name := "helm-cd-test-" + strings.ToLower(rand.Text())
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = exec.CommandContext(cleanup, "docker", "rm", "-f", "-v", name).Run()
	})
	if _, err := command(ctx, nil, "", "docker", "run", "-d", "--name", name,
		"-p", "127.0.0.1::5000", "-v", certificates+":/certs:ro,Z",
		"-e", "REGISTRY_HTTP_TLS_CERTIFICATE=/certs/cert.pem",
		"-e", "REGISTRY_HTTP_TLS_KEY=/certs/key.pem", registryImage); err != nil {
		t.Fatal(err)
	}
	address, err := command(ctx, nil, "", "docker", "port", name, "5000/tcp")
	if err != nil {
		t.Fatal(err)
	}
	hostPort := strings.TrimSpace(string(address))
	host, _, err := net.SplitHostPort(hostPort)
	if err != nil || host != "127.0.0.1" {
		t.Fatalf("unexpected registry binding %q", hostPort)
	}
	pem, err := os.ReadFile(cert)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		t.Fatal("invalid fixture certificate")
	}
	client := http.Client{Timeout: time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
	}}
	defer client.CloseIdleConnections()
	for attempt := 0; attempt < 40; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+hostPort+"/v2/", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return hostPort + "/charts"
			}
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(250 * time.Millisecond):
		}
	}
	log, _ := command(ctx, nil, "", "docker", "logs", name)
	t.Fatalf("disposable OCI registry did not become ready: %s", log)
	return ""
}
