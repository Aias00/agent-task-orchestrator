package host

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestWorkflowSubmissionOriginPrecedence(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", home)
	t.Setenv("ATO_HOME", t.TempDir())
	const id = "00000000-1111-4222-8333-444444444444"
	rollout := filepath.Join(home, "rollout.jsonl")
	if err := os.WriteFile(rollout, []byte(`{"type":"session_meta","payload":{"id":"`+id+`"}}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(home, "state_1.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec("CREATE TABLE threads (id TEXT PRIMARY KEY, rollout_path TEXT)"); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("INSERT INTO threads VALUES (?,?)", id, rollout); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, kind, conv, thread, want string
		bound                          bool
	}{
		{"explicit_agy", "agy", "", id, "agy", false}, {"inferred_agy", "", "synthetic-conversation", id, "agy", false},
		{"verified_codex", "", "", id, "codex", true}, {"plain_cli", "", "", "", "cli", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ATO_SUBMISSION_KIND", tc.kind)
			t.Setenv("ANTIGRAVITY_CONVERSATION_ID", tc.conv)
			t.Setenv("CODEX_THREAD_ID", tc.thread)
			got, err := SubmissionOrigin(t.Context(), ports.Caller{Origin: ports.OriginCLI})
			if err != nil || got.Kind != tc.want || (got.SessionID != nil) != tc.bound || (tc.bound && *got.SessionID != id) {
				t.Fatalf("origin=%+v err=%v", got, err)
			}
		})
	}
}
