package host

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func TestLocalDoctorCodexComponentDisclosure(t *testing.T) {
	const (
		host           = "codex-code-mode-host"
		server         = "codex-exec-server"
		secret         = "synthetic-doctor-credential"
		layoutManifest = `{"layoutVersion":1,"variant":"codex","entrypoint":"bin/codex",` +
			`"execServer":"bin/codex-exec-server","resourcesDir":"codex-resources","pathDir":"codex-path"}`
	)
	tests := []struct {
		name, absent, want, reason string
		malformed, probe           bool
	}{
		{name: "missing code mode host", absent: host, want: host, reason: "standalone_component"},
		{name: "missing exec server", absent: server, want: server, reason: "standalone_component"},
		{name: "complete package", reason: "preflight_not_checked"},
		{name: "missing executable", absent: "codex", reason: "executable_unavailable"},
		{name: "spoofed manifest", absent: host, reason: "standalone_component", malformed: true},
		{name: "spoofed probe output", reason: "identity_mismatch", probe: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			state := t.TempDir()
			root := filepath.Join(state, "private-package")
			marker := filepath.Join(state, "probe-ran")
			t.Setenv("HOME", state)
			t.Setenv("CODEX_HOME", filepath.Join(state, "codex-home"))
			t.Setenv("PATH", "")
			t.Setenv("ATO_REPO_ROOT", "")
			t.Setenv("ATO_CONTROLLER_TOKEN", secret)
			t.Setenv("DOCTOR_FIXTURE_MARKER", marker)
			for _, name := range []string{"CLAUDE", "CURSOR", "PI", "AGY"} {
				t.Setenv("ATO_"+name+"_BIN", filepath.Join(state, "absent"))
			}
			t.Setenv("ATO_CODEX_BIN", filepath.Join(root, "bin/codex"))
			for _, dir := range []string{"bin", "codex-resources", "codex-path"} {
				if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
					t.Fatal(err)
				}
			}
			write := func(path, contents string, mode os.FileMode) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(root, path), []byte(contents), mode); err != nil {
					t.Fatal(err)
				}
			}
			manifest := layoutManifest
			if tc.malformed {
				manifest = strings.Replace(manifest, `"bin/codex-exec-server"`, strconv.Quote(filepath.Join(root, secret, host)), 1)
			}
			write("codex-package.json", manifest, 0600)
			for _, name := range []string{"codex", host, server} {
				if name != tc.absent {
					write(filepath.Join("bin", name), `#!/bin/sh
: > "$DOCTOR_FIXTURE_MARKER"
printf '%s\n' 'Claude Code - starts an interactive session' 'missing or invalid standalone Codex worker component `+host+`' "$DOCTOR_FIXTURE_MARKER" '`+secret+`'
`, 0700)
				}
			}
			write("codex-resources/fixture", "fixture", 0600)
			write("codex-path/fixture", "fixture", 0600)

			layout := Layout{Home: state, StateRoot: state}
			report, err := WorkerDoctor(t.Context(), layout, tc.probe)
			if err != nil {
				t.Fatal(err)
			}
			workers := 0
			for _, worker := range report.WorkerDiagnostics {
				if worker.Provider == ports.ProviderCodex {
					workers++
					if worker.SelectionReason != tc.reason {
						t.Errorf("%s selection reason = %q, want %q", worker.Protocol, worker.SelectionReason, tc.reason)
					}
				}
			}
			if workers != 2 {
				t.Fatalf("expected both Codex worker protocols, got %d", workers)
			}
			disclosed := 0
			for _, diagnostic := range report.Diagnostics {
				want := ""
				if diagnostic.Declaration.Provider == ports.ProviderCodex && diagnostic.Declaration.Role == ports.ProcessWorker {
					want = tc.want
				}
				if diagnostic.Detail != want || diagnostic.Path != nil {
					t.Errorf("unexpected disclosure for %+v: detail %q, path %v", diagnostic.Declaration, diagnostic.Detail, diagnostic.Path)
				}
				if diagnostic.Detail != "" {
					disclosed++
				}
			}
			if tc.want != "" && disclosed == 0 {
				t.Errorf("doctor did not disclose %s", tc.want)
			}
			if _, err := os.Stat(marker); tc.probe && err != nil || !tc.probe && !os.IsNotExist(err) {
				t.Errorf("probe marker stat = %v, probe requested = %t", err, tc.probe)
			}

			assertRedacted := func(report ports.DoctorReport, forbidden ...string) {
				t.Helper()
				payload, err := json.Marshal(report)
				if err != nil {
					t.Fatal(err)
				}
				for _, value := range forbidden {
					if strings.Contains(string(payload), value) {
						t.Error("doctor report contains a forbidden value")
					}
				}
			}
			assertRedacted(report, root, secret, marker, "codex-package.json", "Claude Code - starts an interactive session")
			if tc.want != "" {
				adapter := providerAdapter(layout, settings{})
				raw, err := adapter.Diagnose(t.Context(), ports.DoctorRequest{InspectOnly: true})
				if err != nil {
					t.Fatal(err)
				}
				node := ports.NodeBinding{Instance: "fixture"}
				for _, input := range []ports.DoctorReport{raw, report} {
					remote := record.PublicCapabilities(input, node)
					assertRedacted(remote, root, secret, host, server)
					for _, diagnostic := range remote.Diagnostics {
						if diagnostic.MissingCodexComponent != "" || diagnostic.Detail != "" || diagnostic.Path != nil {
							t.Errorf("remote report retained private diagnostic fields for %+v", diagnostic.Declaration)
						}
					}
				}
			}
		})
	}
}

func TestWorkerDoctorReportsLocalAccessSeparately(t *testing.T) {
	state := t.TempDir()
	absent := filepath.Join(state, "unmounted")
	t.Setenv("HOME", state)
	t.Setenv("PATH", "")
	t.Setenv("ATO_REPO_ROOT", absent)
	if err := os.WriteFile(filepath.Join(state, "settings.json"), []byte(`{"worktree_storage":{"root":"`+absent+`","id":"fixture"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	layout := Layout{StateRoot: state, WorktreesDir: filepath.Join(state, "worktrees")}
	report, err := WorkerDoctor(t.Context(), layout, false)
	if err != nil || report.RepositoryAccess == nil || report.RepositoryAccess.State != ports.WorkerFailedState ||
		report.RepositoryAccess.Source != ports.WorkerRepositorySource || report.WorktreeStorage == nil ||
		report.WorktreeStorage.State != ports.WorkerFailedState || report.WorktreeStorage.Source != ports.WorkerStorageSource {
		t.Fatalf("storage=%+v repository=%+v err=%v", report.WorktreeStorage, report.RepositoryAccess, err)
	}
	if got := nodeWorktreeStorageFact(layout); got.State != ports.WorkerNotChecked {
		t.Fatalf("missing worktree directory = %+v", got)
	}
	if err := os.Mkdir(layout.WorktreesDir, 0700); err != nil {
		t.Fatal(err)
	}
	if got := nodeWorktreeStorageFact(layout); got.State != ports.WorkerPassed {
		t.Fatalf("readable worktree directory = %+v", got)
	}
	if got := worktreeStorageFact(layout, gitops.WorktreeStorage{}); got != nil {
		t.Fatalf("unconfigured external storage = %+v", got)
	}
}
