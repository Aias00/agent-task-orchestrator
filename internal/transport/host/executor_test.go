package host

import (
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestCodexWorkerHostSettings(t *testing.T) {
	layout := Layout{StateRoot: t.TempDir()}
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", home)
	id := "01234567-89ab-cdef-0123-456789abcdef"
	rollout := filepath.Join(home, "fixture.jsonl")
	data := `{"type":"session_meta","payload":{"id":"` + id + `"}}` + "\n" +
		`{"type":"turn_context","payload":{"model":"old","effort":"low"}}` + "\n" +
		`{"type":"turn_context","payload":{"model":"controller-model","effort":"high","sandbox":"danger-full-access"}}` + "\n" +
		`{"type":"turn_context","payload":null}` + "\n" + `{partial`
	if err := os.WriteFile(rollout, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(home, "state_1.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE threads (id TEXT PRIMARY KEY, rollout_path TEXT)"); err != nil {
		t.Fatal(err)
	}
	unverified := "01234567-89ab-cdef-0123-456789abcdee"
	if _, err := db.Exec("INSERT INTO threads VALUES (?, ?), (?, ?)", id, rollout, unverified, rollout); err != nil {
		t.Fatal(err)
	}
	row := ports.TaskRecord{Origin: ports.SubmissionOrigin{Kind: "codex", SessionID: &id}}
	got, err := findCodexRollout(t.Context(), home, id)
	if err != nil || got != rollout {
		t.Fatalf("native rollout = %q, %v", got, err)
	}
	controller := []string{"-c", `model="controller-model"`, "-c", `model_reasoning_effort="high"`}
	for _, tc := range []struct {
		name, settings string
		model          string
		disabled       []string
		sockets        []string
		inherited      []string
	}{
		{"valid", `{"codex_worker_default_model":"host/model[effort=high]","codex_worker_disabled_mcp_servers":["basic-memory",null,1],"codex_worker_local_socket_dirs":[]}`,
			"host/model[effort=high]", []string{"basic-memory"}, []string{}, nil},
		{"invalid", `{"codex_worker_default_model":"--invalid","codex_worker_disabled_mcp_servers":true,"codex_worker_local_socket_dirs":["/private/tmp",1]}`,
			"", nil, nil, controller},
		{"absent", `{}`, "", nil, nil, controller},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(layout.StateRoot, "settings.json"), []byte(tc.settings), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := readSettings(layout)
			if err != nil {
				t.Fatal(err)
			}
			a := providerAdapter(layout, cfg)
			if a.Config.CodexHome != home || a.Config.CodexDefaultModel != tc.model ||
				!slices.Equal(a.Config.CodexDisabledMCP, tc.disabled) || !slices.Equal(a.Config.CodexLocalSockets, tc.sockets) ||
				(a.Config.CodexLocalSockets == nil) != (tc.sockets == nil) {
				t.Fatal("host worker settings were decoded incorrectly")
			}
			options := newExecutor(&LocalQueries{Layout: layout}, a).WorkerOptions
			agent := ports.AgentSelection{Kind: ports.ProviderCodex}
			args, err := options(t.Context(), row, agent)
			if err != nil || !slices.Equal(args, tc.inherited) {
				t.Fatalf("controller selection = %v, %v", args, err)
			}
			explicit := "explicit-model"
			for _, selected := range []ports.AgentSelection{
				{Kind: ports.ProviderCodex, Model: &explicit},
				contract.EffectiveWorker(ports.WorkerContract{Agent: agent, LegacyModel: &explicit}),
				{Kind: ports.ProviderClaude},
				{Kind: ports.ProviderDSH},
			} {
				if got, err := options(t.Context(), row, selected); err != nil || len(got) != 0 {
					t.Fatalf("unexpected controller options for %s: %v, %v", selected.Kind, got, err)
				}
			}
			unverifiedRow := row
			unverifiedRow.Origin.SessionID = &unverified
			if got, err := options(t.Context(), unverifiedRow, agent); err != nil || len(got) != 0 {
				t.Fatalf("inherited an unverified rollout: %v, %v", got, err)
			}
		})
	}
}
