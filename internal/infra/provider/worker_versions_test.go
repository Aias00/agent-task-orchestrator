package provider

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
)

func versionFixture(t *testing.T) (*WorkerVersions, string) {
	t.Helper()
	home := t.TempDir()
	bin := filepath.Join(home, "bin")
	if err := os.Mkdir(bin, 0700); err != nil {
		t.Fatal(err)
	}
	inspector := platform.Inspector{}
	exec := platform.Executor{Inspector: inspector}
	a := Adapter{Exec: exec, Inspector: inspector, Config: Config{
		Env:               []string{"HOME=" + home, "PATH=" + bin + ":/bin:/usr/bin"},
		WorkerReleaseRoot: filepath.Join(home, "managed"),
	}, Sandbox: migrationSandbox{
		diagnose: func(q ports.SandboxRequest) ports.CapabilityDiagnostic {
			available := true
			return ports.CapabilityDiagnostic{Declaration: ports.CapabilityDeclaration{Supported: true, Provider: q.Provider}, Available: &available}
		},
		runWithHooks: func(_ ports.SandboxRequest, cmd ports.ExecRequest, hooks ports.ExecHooks) (ports.ProcessResult, error) {
			return exec.Run(t.Context(), cmd, hooks)
		},
	}}
	m := &WorkerVersions{Adapter: a, Config: WorkerReleaseConfig{Manifest: filepath.Join(home, "manifest.json"), AllowRemote: true},
		Maintenance: func(ctx context.Context) (ports.FileLease, error) {
			return (platform.Locks{}).TryAcquire(ctx, filepath.Join(home, "admission.lock"), true)
		}}
	return m, bin
}

func versionWrite(t *testing.T, path string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatal(err)
	}
}

func versionScript(version, help, prefix, run string) string {
	return "#!/bin/sh\n" + prefix + "\nfor arg do\n case \"$arg\" in\n --version) printf '%s\\n' '" + version +
		"'; exit 0;;\n --help) cat <<'WORKER_HELP'\n" + help + "\nWORKER_HELP\n exit 0;;\n esac\ndone\n" + run + "\n"
}

func workerArchive(t *testing.T, name, body string, extra *tar.Header) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	ar := tar.NewWriter(gz)
	if extra != nil {
		if err := ar.WriteHeader(extra); err != nil {
			t.Fatal(err)
		}
	}
	if err := ar.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0755, Size: int64(len(body))}); err != nil {
		t.Fatal(err)
	}
	if _, err := ar.Write([]byte(body)); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(ar.Close(), gz.Close()); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func manifestFixture(t *testing.T, m *WorkerVersions, kind ports.ProviderKind, version string, data []byte, digest ports.SHA256) installedWorker {
	t.Helper()
	if digest == "" {
		digest = contract.SHA256(data)
	}
	versionWrite(t, filepath.Join(filepath.Dir(m.Config.Manifest), "worker.tar.gz"), data, 0600)
	raw, err := json.Marshal(map[string]any{"version": 1, "releases": []workerRelease{
		{Provider: kind, OS: runtime.GOOS, Arch: runtime.GOARCH, Version: version, File: "worker.tar.gz", SHA: digest},
	}})
	if err != nil {
		t.Fatal(err)
	}
	versionWrite(t, m.Config.Manifest, raw, 0600)
	return installedWorker{Version: version, SHA: digest}
}

func TestWorkerVersionInventory(t *testing.T) {
	m, bin := versionFixture(t)
	ctx := t.Context()
	claude := filepath.Join(bin, "claude")
	claudeHelp := fixtureWorkerHelp(ports.ProviderClaude, nil)
	versionWrite(t, claude, []byte(versionScript("1.2.3 (Claude Code)", strings.ReplaceAll(claudeHelp, "--restricted", ""), "", "exit 7")), 0700)
	cursor := filepath.Join(bin, "cursor-agent")
	versionWrite(t, cursor, []byte(versionScript("9.9.9", "Grok Build TUI", "", "exit 7")), 0700)
	m.Adapter.Config.Env = append(m.Adapter.Config.Env, "ATO_CURSOR_BIN="+cursor)
	pi := filepath.Join(bin, "pi")
	piHelp := fixtureWorkerHelp(ports.ProviderPi, nil)
	versionWrite(t, pi, []byte(versionScript("1.0.0", strings.ReplaceAll(piHelp, "--no-mcp", ""),
		`for arg do [ "$arg" != "--no-mcp" ] || exit 3; done`, "exit 7")), 0700)
	manifestFixture(t, m, ports.ProviderClaude, "1.3.0", []byte("preview does not read this archive"), "")
	report, err := m.Refresh(ctx)
	if err != nil {
		t.Fatal(err)
	}
	d := diagnosticFor(t, report, ports.ProviderClaude, "batch")
	if d.MeasuredVersion != "1.2.3" || d.Preflight.State != ports.WorkerFailedState || d.SelectionReason != "protocol_mismatch" ||
		!slices.Equal(d.AvailableVersions, []string{"1.3.0"}) || d.CLILogin.State != ports.WorkerUnknown || d.Quota.State != ports.WorkerNotChecked {
		t.Fatalf("Claude: %+v", d)
	}
	d = diagnosticFor(t, report, ports.ProviderPi, "batch")
	if d.MeasuredVersion != "1.0.0" || d.SelectionReason != "protocol_mismatch" {
		t.Fatalf("Pi unsupported flag: %+v", d)
	}
	d = diagnosticFor(t, report, ports.ProviderCursor, "batch")
	if d.MeasuredVersion != "" || !d.Pinned || d.Management != "explicit_pin" || d.SelectionReason != "identity_mismatch" {
		t.Fatalf("wrong product: %+v", d)
	}
	d = diagnosticFor(t, report, ports.ProviderDSH, "headless_ndjson")
	if d.Management != "unsupported" {
		t.Fatalf("DSH: %+v", d)
	}
	d = diagnosticFor(t, report, ports.ProviderCodex, "app_server")
	if d.MeasuredVersion != "" {
		t.Fatalf("absent Codex: %+v", d)
	}
	view := contract.WorkerInventory(ports.NodeBinding{}, true, report.WorkerDiagnostics, time.Now().Add(ports.WorkerDiagnosticTTL+time.Second))
	if d := diagnosticFor(t, ports.DoctorReport{WorkerDiagnostics: view.Workers}, ports.ProviderClaude, "batch"); d.Freshness != "stale" {
		t.Fatalf("freshness: %+v", d)
	}
	versionWrite(t, claude, []byte(versionScript("1.3.0 (Claude Code)", claudeHelp, "", "exit 7")), 0700)
	versionWrite(t, cursor, []byte(versionScript("1.2.3", cursorHelpFixture,
		`if [ "${1:-}" = --version ]; then printf '%s
' 'Keychain is locked' >&2; exit 1; fi`, "exit 7")), 0700)
	if d := diagnosticFor(t, m.Cached(), ports.ProviderClaude, "batch"); d.MeasuredVersion != "1.2.3" {
		t.Fatal("cached version changed without refresh")
	}
	report, err = m.Refresh(ctx)
	d = diagnosticFor(t, report, ports.ProviderClaude, "batch")
	if err != nil || d.Preflight.State != ports.WorkerPassed || d.MeasuredVersion != "1.3.0" || d.Sandbox[0].Fact.State != ports.WorkerPassed {
		t.Fatalf("refresh: %+v %v", d, err)
	}
	d = diagnosticFor(t, report, ports.ProviderCursor, "batch")
	if d.VersionProbe != "keychain_locked" || d.Preflight.State != ports.WorkerPassed || d.MeasuredVersion != "" ||
		d.CLILogin.State != ports.WorkerUnknown {
		t.Fatalf("keychain and protocol facts conflated: %+v", d)
	}
}

func TestWorkerVersionRollback(t *testing.T) {
	m, bin := versionFixture(t)
	ctx := t.Context()
	kind := ports.ProviderCursor
	old := filepath.Join(bin, "cursor-agent")
	versionWrite(t, old, []byte(versionScript("1.2.3", cursorHelpFixture, "", "exit 7")), 0700)
	request := func(key string) ports.WorkerVersionRequest {
		return ports.WorkerVersionRequest{Key: ports.RequestKey(key), Provider: kind, Version: "2.0.0", Confirm: true}
	}
	checkOld := func() {
		t.Helper()
		got := m.Adapter.selectWorker(ctx, kind, ports.WorkerBatch, true)
		if got.code != ok || filepath.Base(got.path) != filepath.Base(old) ||
			contract.ReportedWorkerVersion(m.Adapter.version(ctx, got.path, kind)) != "1.2.3" {
			t.Fatalf("old worker lost: %+v", got)
		}
	}
	for _, tc := range []struct {
		key, stage, script string
		badDigest          bool
		header             *tar.Header
	}{
		{"digest", "digest", versionScript("2.0.0", cursorHelpFixture, "", "exit 7"), true, nil},
		{"traversal", "unpack", "", false, &tar.Header{Name: "../outside", Typeflag: tar.TypeReg, Mode: 0755}},
		{"link", "unpack", "", false, &tar.Header{Name: "bin/link", Typeflag: tar.TypeSymlink, Linkname: old}},
		{"protocol", "candidate_protocol", versionScript("2.0.0", "Start the Cursor Agent", "", "exit 7"), false, nil},
		{"after_switch", "post_switch_version", versionScript("2.0.0", cursorHelpFixture,
			`case "$0:$1" in */.stage-*/*:*) ;; *:--version) printf '%s\n' 3.0.0; exit 0;; esac`, "exit 7"), false, nil},
	} {
		t.Run(tc.key, func(t *testing.T) {
			digest := ports.SHA256("")
			if tc.badDigest {
				digest = contract.SHA256([]byte("incorrect"))
			}
			manifestFixture(t, m, kind, "2.0.0", workerArchive(t, "bin/cursor-agent", tc.script, tc.header), digest)
			got, err := m.Upgrade(ctx, ports.NodeBinding{}, request(tc.key))
			if err != nil || got.Result != "failed" || got.Stage != tc.stage || (tc.key == "after_switch" && got.Rollback != "verified") {
				t.Fatalf("receipt: %+v %v", got, err)
			}
			checkOld()
		})
	}
	if _, err := os.Stat(filepath.Join(m.root(), "outside")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("archive wrote outside its package: %v", err)
	}
	// Pass help and version in both directories but fail the installed
	// package's sandbox check. The running selection must still roll back.
	sandbox := m.Adapter.Sandbox.(migrationSandbox)
	fixtureRun := sandbox.runWithHooks
	sandbox.runWithHooks = func(req ports.SandboxRequest, cmd ports.ExecRequest, hooks ports.ExecHooks) (ports.ProcessResult, error) {
		if !strings.Contains(req.WorkerReleaseDir, ".stage-") {
			return ports.ProcessResult{Code: ports.ErrUnsupportedCapability}, nil
		}
		return fixtureRun(req, cmd, hooks)
	}
	m.Adapter.Sandbox = sandbox
	manifestFixture(t, m, kind, "2.0.0", workerArchive(t, "bin/cursor-agent",
		versionScript("2.0.0", cursorHelpFixture, "# sandbox fixture", "exit 7"), nil), "")
	failedSandbox, err := m.Upgrade(ctx, ports.NodeBinding{}, request("sandbox"))
	if err != nil || failedSandbox.Stage != "post_switch_sandbox" || failedSandbox.Rollback != "verified" {
		t.Fatalf("sandbox rollback receipt: %+v %v", failedSandbox, err)
	}
	checkOld()
	lock, err := m.lock(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	_, err = m.Upgrade(ctx, ports.NodeBinding{}, request("busy"))
	var api *ports.APIError
	if !errors.As(err, &api) || api.Code != ports.ErrBusy {
		t.Fatalf("concurrent call: %v", err)
	}
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	state, err := readWorkerState(m.root())
	if err != nil {
		t.Fatal(err)
	}
	witness := measureWorker(ctx, m.Adapter, kind, "").witness
	crash := request("crash")
	state.Active[kind] = installedWorker{Version: crash.Version, SHA: contract.SHA256([]byte("crash"))}
	state.Pending = &workerChange{ID: workerChangeID(crash), Witness: witness, Receipt: m.receipt(ports.NodeBinding{}, crash)}
	if err := m.write(state); err != nil {
		t.Fatal(err)
	}
	checkOld()
	restarted := WorkerVersions{Adapter: m.Adapter, Config: m.Config, Maintenance: m.Maintenance}
	if err := restarted.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	r, err := restarted.Status(ports.WorkerVersionRequest{Key: crash.Key})
	if err != nil || r.Stage != "interrupted" || r.Rollback != "verified" || r.After != "1.2.3" {
		t.Fatalf("recovered receipt %+v: %v", r, err)
	}
	checkOld()
}

func TestWorkerRefreshUpdatesStorage(t *testing.T) {
	m, _ := versionFixture(t)
	count := 0
	m.ObserveStorage = func() *ports.WorkerDiagnosticFact {
		count++
		fact := contract.WorkerFact(ports.WorkerPassed, ports.WorkerStorageSource, time.Now(), "none")
		return &fact
	}
	for i := 1; i <= 2; i++ {
		report, err := m.Refresh(t.Context())
		if err != nil || report.WorktreeStorage == nil || m.Cached().WorktreeStorage != report.WorktreeStorage || count != i {
			t.Fatalf("refresh %d count=%d err=%v", i, count, err)
		}
	}
}
