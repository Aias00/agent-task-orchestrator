package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	"github.com/Aias00/agent-task-orchestrator/internal/webhook"
)

func TestLoadAutomationAllowedHosts(t *testing.T) {
	for _, tc := range []struct {
		name    string
		hosts   []string
		invalid bool
	}{
		{name: "omitted"},
		{name: "valid", hosts: []string{"webhooks.example.com", "127.0.0.1:8789", "[::1]:8789"}},
		{name: "empty", hosts: []string{""}, invalid: true},
		{name: "uppercase", hosts: []string{"WEBHOOKS.example.com"}, invalid: true},
		{name: "untrimmed", hosts: []string{" webhooks.example.com "}, invalid: true},
		{name: "whitespace", hosts: []string{"webhooks\u00a0.example.com"}, invalid: true},
		{name: "control", hosts: []string{"webhooks.example.com\x7f"}, invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := json.Marshal(automationConfig{Control: "fixture", AllowedHosts: tc.hosts})
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "automation.json")
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			settings, err := loadAutomation(path)
			if tc.invalid {
				var api *ports.APIError
				if !errors.As(err, &api) || api.Code != ports.ErrInvalidServerConfig {
					t.Fatalf("expected invalid server config, got %v", err)
				}
				return
			}
			want := make(map[string]bool, len(tc.hosts))
			for _, host := range tc.hosts {
				want[host] = true
			}
			if err != nil || !maps.Equal(settings.ingress.AllowedHosts, want) {
				t.Fatalf("loadAutomation allowed hosts = %v, error = %v, want %v", settings.ingress.AllowedHosts, err, want)
			}
		})
	}
}

func TestAutomationWebhookFlags(t *testing.T) {
	// A missing config distinguishes successful flag parsing from a usage error.
	config := filepath.Join(t.TempDir(), "missing.json")
	for _, tc := range []struct {
		name   string
		action string
		flags  []string
		want   ports.ErrorCode
	}{
		{"unix with TLS", "serve-webhooks", []string{"--uds=/tmp/ato.sock", "--tls-cert=cert.pem", "--tls-key=key.pem"}, ports.ErrUsage},
		{"unix with empty TLS flags", "serve-webhooks", []string{"--uds=/tmp/ato.sock", "--tls-cert=", "--tls-key="}, ports.ErrUsage},
		{"unix with custom listen", "serve-webhooks", []string{"--uds=/tmp/ato.sock", "--listen=127.0.0.1:8790"}, ports.ErrUsage},
		{"unix with default listen", "serve-webhooks", []string{"--uds=/tmp/ato.sock", "--listen=127.0.0.1:8789"}, ports.ErrInvalidServerConfig},
		{"certificate only", "serve-webhooks", []string{"--tls-cert=cert.pem"}, ports.ErrUsage},
		{"key only", "serve-webhooks", []string{"--tls-key=key.pem"}, ports.ErrUsage},
		{"non-loopback plaintext", "serve-webhooks", []string{"--listen=0.0.0.0:8789"}, ports.ErrUsage},
		{"hostname plaintext", "serve-webhooks", []string{"--listen=localhost:8789"}, ports.ErrUsage},
		{"IPv6 loopback plaintext", "serve-webhooks", []string{"--listen=[::1]:8789"}, ports.ErrInvalidServerConfig},
		{"non-loopback TLS", "serve-webhooks", []string{"--listen=0.0.0.0:8789", "--tls-cert=cert.pem", "--tls-key=key.pem"}, ports.ErrInvalidServerConfig},
		{"no worker", "serve-webhooks", []string{"--no-worker"}, ports.ErrInvalidServerConfig},
		{"unix on migrate", "migrate", []string{"--uds=/tmp/ato.sock"}, ports.ErrUsage},
		{"certificate on advance", "advance", []string{"--tls-cert=cert.pem"}, ports.ErrUsage},
		{"key on drain", "drain", []string{"--tls-key=key.pem"}, ports.ErrUsage},
		{"explicit false on disable", "disable", []string{"--no-worker=false"}, ports.ErrUsage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, stderr bytes.Buffer
			argv := append([]string{"automation", tc.action, "--config", config}, tc.flags...)
			exit := Run(t.Context(), Options{Out: &out, Err: &stderr}, argv)
			var result envelope.Result
			if err := json.Unmarshal(out.Bytes(), &result); err != nil {
				t.Fatalf("invalid CLI envelope: %v (stdout=%q stderr=%q)", err, out.String(), stderr.String())
			}
			if exit != envelope.ExitCode(tc.want) || result.Error == nil || result.Error.Code != tc.want {
				t.Fatalf("wanted %s, got exit %d (stdout=%q stderr=%q)", tc.want, exit, out.String(), stderr.String())
			}
		})
	}
}

func TestAutomationServeWebhooksUnix(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("ATO_HOME", filepath.Join(root, "ato"))
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex"))
	for _, name := range []string{"ATO_PG_DSN", "ATO_CONTROLLER_TOKEN", "ATO_NODE_TOKEN", "ATO_TRANSPORT_CREDENTIAL_NAMES"} {
		t.Setenv(name, "")
	}
	t.Setenv("ATO_WEBHOOK_FIXTURE_SECRET", "synthetic-fixture-secret")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	layout := host.LayoutFromEnv()
	must(sqlite.MigrateProjects(t.Context(), layout.TasksDB, "fixture"))
	services := &host.Services{
		App:     &application.Local{Launcher: &runtime.Launcher{}},
		Gateway: &gateway.Gateway{},
		Layout:  layout,
		Queries: &host.LocalQueries{},
	}
	t.Cleanup(func() { must(services.Close()) })
	config := filepath.Join(root, "automation.json")
	must(os.WriteFile(config, []byte(`{
		"control_id": "fixture",
		"allowed_hosts": ["webhooks.example.com"],
		"sources": {"fixture": {
			"project_id": "project-00000000000000000000000000000000",
			"rule": "fixture",
			"provider": "synthetic",
			"repository": "example-org/demo",
			"secret_env": "ATO_WEBHOOK_FIXTURE_SECRET"
		}}
	}`), 0600))

	// Use a short, canonical base so the socket fits even when TMPDIR is long.
	base, err := filepath.EvalSymlinks("/tmp")
	must(err)
	dir, err := os.MkdirTemp(base, "ato-wh-") // MkdirTemp creates the directory with mode 0700.
	must(err)
	t.Cleanup(func() { must(os.RemoveAll(dir)) })
	sock := filepath.Join(dir, "webhook.sock")
	ctx, cancel := context.WithCancel(t.Context())
	var out, stderr bytes.Buffer
	var exit int
	done := make(chan struct{})
	go func() {
		defer close(done)
		opts := Options{Host: services, Gateway: services.Gateway, Out: &out, Err: &stderr}
		exit = Run(ctx, opts, []string{"automation", "serve-webhooks", "--config", config, "--uds", sock, "--no-worker"})
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
			if exit != 0 {
				t.Errorf("serve-webhooks exit %d (stdout=%q stderr=%q)", exit, out.String(), stderr.String())
			}
		case <-time.After(6 * time.Second):
			t.Error("serve-webhooks did not shut down")
		}
		if _, err := os.Lstat(sock); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("Unix socket was not removed on shutdown: %v", err)
		}
	})

	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", sock)
	}}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: time.Second}
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		resp, err := client.Get("http://webhooks.example.com" + webhook.AutomationPath + "fixture")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode != http.StatusMethodNotAllowed || resp.Header.Get("Allow") != http.MethodPost {
				t.Fatalf("GET on configured webhook returned %s, Allow=%q", resp.Status, resp.Header.Get("Allow"))
			}
			break
		}
		select {
		case <-done:
			t.Fatalf("serve-webhooks exited before serving requests: %v", err)
		case <-deadline.C:
			t.Fatalf("could not reach webhook listener: %v", err)
		case <-time.After(20 * time.Millisecond):
		}
	}
	resp, err := client.Get("http://other.example.com" + webhook.AutomationPath + "fixture")
	must(err)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("disallowed Host returned %s, want 403 Forbidden", resp.Status)
	}
}
