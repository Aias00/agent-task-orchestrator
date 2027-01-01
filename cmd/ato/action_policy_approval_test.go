package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func TestActionPolicyApprovalCLI(t *testing.T) {
	f := legacyRuntimeCLI(t, fixtureFindOutput+`printf 'x\n' >> delivered.txt
`+fixtureWorkerOK)
	settings := filepath.Join(host.LayoutFromEnv().StateRoot, "settings.json")
	if err := os.WriteFile(settings, []byte(`{"action_policy":{"version":1,"actions":{"host_check":"ASK"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	args := f.spec(t, `{"objective":"policy approval","scope":"delivered.txt","authorization":"synthetic fixture","acceptance":[{"id":"check","kind":"command","description":"file exists","checks":[["/bin/sh","-c","test -f delivered.txt"]]}]}`, "")
	raw := f.call(t, append([]string{"run"}, args...)...)
	var submitted struct {
		Task ports.TaskBinding `json:"task"`
	}
	if err := json.Unmarshal(raw, &submitted); err != nil {
		t.Fatal(err)
	}
	var row ports.TaskRecord
	var err error
	for i := 0; i < 300; i++ {
		row, err = f.store.Task(t.Context(), submitted.Task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if row.Summary.State != "running" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if row.Summary.State != "blocked" || row.Summary.Blocker == nil || *row.Summary.Blocker != ports.ErrForbidden {
		f.logRuntimeState(t)
		t.Fatalf("ASK did not block the task: state=%s blocker=%v", row.Summary.State, row.Summary.Blocker)
	}
	questions, err := f.store.Questions(t.Context(), &submitted.Task.ID, nil)
	if err != nil || len(questions) != 1 || questions[0].Kind != "action_policy" {
		t.Fatalf("policy question = %+v, err=%v", questions, err)
	}
	f.call(t, "answer", string(questions[0].ID), "--task-id", string(submitted.Task.ID), "--answer", "approve")
	f.call(t, "resume", string(submitted.Task.ID), "--foreground")
	row, err = f.store.Task(t.Context(), submitted.Task.ID)
	if err != nil || row.Summary.State != "completed" {
		t.Fatalf("approved resume did not complete: state=%s err=%v", row.Summary.State, err)
	}
	data, err := os.ReadFile(filepath.Join(row.Worktree.Path, "delivered.txt"))
	if err != nil || string(data) != "x\n" {
		t.Fatalf("worker was dispatched again: %q err=%v", data, err)
	}
}
