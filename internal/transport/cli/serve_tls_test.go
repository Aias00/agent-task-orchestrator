package cli

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func serveTLSFixture(t *testing.T) (string, string, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	dir := t.TempDir()
	certPath, keyPath := filepath.Join(dir, "serve.crt"), filepath.Join(dir, "serve.key")
	if err := os.WriteFile(certPath, certPEM, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, keyPEM, 0600); err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(certPEM) {
		t.Fatal("failed to add test certificate")
	}
	return certPath, keyPath, pool
}

func TestServeAcceptsTLSFlagsBeforeBootstrap(t *testing.T) {
	dir := t.TempDir()
	for _, args := range [][]string{
		{"serve", "--config", filepath.Join(dir, "missing.json"), "--tls-cert", "fixture.crt", "--tls-key", "fixture.key"},
		{"serve", "--config", filepath.Join(dir, "missing.json"), "--tls-cert", "fixture.crt"},
		{"serve", "--config", filepath.Join(dir, "missing.json"), "--tls-key", "fixture.key"},
	} {
		var out, stderr bytes.Buffer
		code, handled := RunStandalone(t.Context(), Options{Out: &out, Err: &stderr}, args)
		if !handled {
			t.Fatalf("%v: serve did not claim the CLI entry point", args)
		}
		serviceUnixError(t, ports.ErrInvalidServerConfig, code, out.Bytes())
	}
}

func TestServeRoleTLSHandshake(t *testing.T) {
	certPath, keyPath, pool := serveTLSFixture(t)
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := probe.Addr().String()
	if err := probe.Close(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	var out, stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- serveRole(ctx, Options{Out: &out, Err: &stderr}, addr, "", certPath, keyPath, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, "tls-ok")
		}))
	}()
	client := &http.Client{Timeout: time.Second, Transport: &http.Transport{
		DisableKeepAlives: true,
		TLSClientConfig:   &tls.Config{RootCAs: pool, ServerName: "127.0.0.1"},
	}}
	var body []byte
	for deadline := time.Now().Add(3 * time.Second); ; {
		resp, requestErr := client.Get("https://" + addr + "/health")
		if requestErr == nil {
			body, requestErr = io.ReadAll(resp.Body)
			resp.Body.Close()
			if requestErr != nil || resp.StatusCode != http.StatusOK || string(body) != "tls-ok" {
				t.Fatalf("unexpected TLS response: status=%v body=%q err=%v", resp.StatusCode, body, requestErr)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("TLS listener never answered: %v (out=%s err=%s)", requestErr, out.String(), stderr.String())
		}
		select {
		case code := <-done:
			t.Fatalf("TLS server exited %d before listening: %s %s", code, out.String(), stderr.String())
		case <-time.After(20 * time.Millisecond):
		}
	}
	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("TLS server exit %d: %s %s", code, out.String(), stderr.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("TLS server did not shut down")
	}
}

func TestServeRoleRejectsIncompleteTLSPair(t *testing.T) {
	certPath, _, _ := serveTLSFixture(t)
	var out bytes.Buffer
	code := serveRole(t.Context(), Options{Out: &out, Err: &out}, "127.0.0.1:0", "", certPath, "", http.NotFoundHandler())
	serviceUnixError(t, ports.ErrInvalidServerConfig, code, out.Bytes())
}
