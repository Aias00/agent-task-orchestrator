package host

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestRetryWorkerModelPrecedenceReachesCLI(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(root, "codex")
	if err := os.Mkdir(home, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", root)
	t.Setenv("CODEX_HOME", home)
	layout := Layout{StateRoot: root}
	session := "11111111-2222-4333-8444-555555555555"
	rollout := filepath.Join(home, "fixture.jsonl")
	write := func(path, data string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), mode); err != nil {
			t.Fatal(err)
		}
	}
	write(rollout, `{"type":"session_meta","payload":{"id":"`+session+`"}}
{"type":"turn_context","payload":{"model":"controller-model","effort":"high","approval_policy":"on-request","sandbox_policy":{"type":"workspace-write","network_access":false}}}
`, 0600)
	db, err := sql.Open("sqlite", filepath.Join(home, "state_1.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec("CREATE TABLE threads(id TEXT PRIMARY KEY,rollout_path TEXT)"); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("INSERT INTO threads VALUES(?,?)", session, rollout); err != nil {
		t.Fatal(err)
	}
	bin, transcript := filepath.Join(root, "codex-fixture"), filepath.Join(root, "argv")
	write(bin, `#!/bin/sh
if [ "$1" = exec ] && [ "$2" = --help ]; then
    printf '%s\n' 'Usage: codex exec [OPTIONS] --sandbox --json --output-schema --output-last-message'
    exit 0
fi
printf '%s\n' "$@" > "$ATO_FIXTURE_TRANSCRIPT"
while [ "$#" -gt 0 ]; do
    if [ "$1" = "-o" ]; then
        output="$2"
        break
    fi
    shift
done
cat >/dev/null
printf '%s\n' '{"status":"completed","summary":"fixture","blocker":"","next_step":""}' > "$output"
`, 0700)
	row := ports.TaskRecord{Origin: ports.SubmissionOrigin{Kind: "codex", SessionID: &session}}
	for _, tc := range []struct {
		name, local, explicit, want string
		legacy                      bool
	}{
		{"task-only", "", "task-model", "task-model", false},
		{"task-over-host", "local-default", "task-model", "task-model", true},
		{"controller", "", "", "", false},
		{"host-over-controller", "local-default", "", "local-default", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings := settings{}
			if tc.local != "" {
				settings.CodexDefaultModel = json.RawMessage(`"` + tc.local + `"`)
			}
			a := providerAdapter(layout, settings)
			a.Config.Env = []string{"PATH=/usr/bin:/bin", "ATO_FIXTURE_TRANSCRIPT=" + transcript}
			a.Config.Executables = map[ports.ProviderKind]string{ports.ProviderCodex: bin}
			worker := ports.WorkerContract{Agent: ports.AgentSelection{Kind: ports.ProviderCodex, Transport: ports.WorkerBatch}}
			if tc.explicit != "" {
				if tc.legacy {
					worker.LegacyModel = &tc.explicit
				} else {
					worker.Agent.Model = &tc.explicit
				}
			}
			selection := contract.EffectiveWorker(worker)
			controller, err := newExecutor(&LocalQueries{Layout: layout}, a).WorkerOptions(t.Context(), row, selection)
			if err != nil {
				t.Fatal(err)
			}
			binding := ports.RunBinding{Task: ports.TaskBinding{ID: "task-0123456789abcdef0123456789abcdef"}, RunID: "run-0123456789abcdef0123456789abcdef", Attempt: 1, Owner: "fixture"}
			prompt := "synthetic model selection"
			net := false
			req := ports.WorkerRequest{Agent: selection, Prompt: prompt, ControllerArgs: controller,
				Worktree: t.TempDir(), RuntimeDir: filepath.Join(t.TempDir(), "run"),
				Sandbox: ports.SandboxPolicy{Mode: ports.SandboxWorkspaceWrite, NetworkAccess: &net},
				Dispatch: ports.DispatchIntent{Run: binding, Worker: selection, PromptSHA: contract.SHA256([]byte(prompt)),
					Ref: ports.EventRef{TaskID: binding.Task.ID, RunID: &binding.RunID, ID: 1, SourceInstance: "fixture"}},
			}
			result, err := a.RunWorker(t.Context(), req)
			if err != nil || !result.Reported || result.Status != ports.WorkerCompleted {
				t.Fatalf("worker=%+v err=%v", result, err)
			}
			raw, err := os.ReadFile(transcript)
			if err != nil {
				t.Fatal(err)
			}
			args := strings.Split(strings.TrimSpace(string(raw)), "\n")
			model, sandbox := slices.Index(args, "--model"), slices.Index(args, "--sandbox")
			if sandbox < 0 || args[sandbox+1] != "workspace-write" || !slices.Contains(args, `approval_policy="never"`) ||
				slices.Contains(args, `approval_policy="on-request"`) || !slices.Contains(args, "sandbox_workspace_write.network_access=false") {
				t.Fatalf("controller selection expanded launch permissions: %q", args)
			}
			hasModel, hasEffort := slices.Contains(args, `model="controller-model"`), slices.Contains(args, `model_reasoning_effort="high"`)
			if tc.want == "" {
				if model >= 0 || !hasModel || !hasEffort {
					t.Fatalf("missing controller selection: %q", args)
				}
			} else if model < 0 || args[model+1] != tc.want || hasModel || hasEffort {
				t.Fatalf("model precedence did not reach launch: %q", args)
			}
		})
	}
}
