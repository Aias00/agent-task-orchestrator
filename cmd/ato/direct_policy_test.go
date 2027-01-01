package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func TestDirectPolicyFix(t *testing.T) {
	for _, kind := range []string{"task_admission", "task_admission_deny", "host_check_commit", "host_check", "git_publication", "git_publication_deny"} {
		t.Run(kind, func(t *testing.T) {
			f := legacyRuntimeCLI(t, fixtureFindOutput+"printf 'worked\\n' >> worker.txt\n"+fixtureWorkerOK)
			act := strings.TrimSuffix(kind, "_commit")
			decision := "ASK"
			if strings.HasSuffix(kind, "_deny") {
				act = strings.TrimSuffix(act, "_deny")
				decision = "DENY"
			}
			settings := filepath.Join(host.LayoutFromEnv().StateRoot, "settings.json")
			requireNoError(t, os.WriteFile(settings, []byte(`{"action_policy":{"version":1,"actions":{"`+act+`":"`+decision+`"}}}`), 0600))
			commit := "false"
			if kind == "host_check_commit" || kind == "git_publication" || kind == "git_publication_deny" {
				commit = "true"
			}
			args := f.spec(t, `{"objective":"policy","scope":"worker.txt","authorization":"fixture","commit_on_completion":`+commit+`,"acceptance":[{"id":"check","kind":"command","description":"file","checks":[["/bin/sh","-c","test -f worker.txt"]]}]}`, "")
			if strings.HasPrefix(kind, "task_admission") {
				cmd := exec.CommandContext(t.Context(), f.bin, append([]string{"--ato-cli-fixture", "run", "--foreground"}, args...)...)
				cmd.Dir = f.root
				out, _ := cmd.Output()
				raw := json.RawMessage(out)
				t.Logf("admission=%s", raw)
				if decision == "DENY" {
					tasks, err := f.store.Tasks(t.Context(), nil)
					requireNoError(t, err)
					questions, err := f.store.Questions(t.Context(), nil, nil)
					requireNoError(t, err)
					if len(tasks) != 0 || len(questions) != 0 {
						t.Fatalf("denied admission left durable state: tasks=%d questions=%d", len(tasks), len(questions))
					}
					return
				}
				qs, err := f.store.Questions(t.Context(), nil, nil)
				requireNoError(t, err)
				if len(qs) != 0 {
					t.Logf("q=%+v", qs)
				}
				if len(qs) != 1 {
					t.Fatal("expected one admission question")
				}
				row, err := f.store.Task(t.Context(), qs[0].TaskID)
				requireNoError(t, err)
				active, err := f.store.ActiveRunID(t.Context(), qs[0].TaskID)
				requireNoError(t, err)
				if active != nil || row.Summary.State != "blocked" || row.Summary.Blocker == nil || *row.Summary.Blocker != ports.ErrForbidden {
					t.Fatalf("admission was not held before approval: state=%s blocker=%v active=%v", row.Summary.State, row.Summary.Blocker, active)
				}
				if _, err := os.Stat(filepath.Join(row.Worktree.Path, "worker.txt")); !os.IsNotExist(err) {
					t.Fatalf("worker ran before admission approval: err=%v", err)
				}
				f.call(t, "answer", string(qs[0].ID), "--task-id", string(qs[0].TaskID), "--answer", "approve")
				f.call(t, "resume", string(qs[0].TaskID), "--foreground")
				row, err = f.store.Task(t.Context(), qs[0].TaskID)
				requireNoError(t, err)
				if row.Summary.State != "completed" {
					t.Fatalf("admission state=%s", row.Summary.State)
				}
				return
			}
			id := runtimeTaskID(t, f.call(t, append([]string{"run", "--foreground"}, args...)...))
			wait := func() (ports.TaskRecord, []ports.Question, map[string]json.RawMessage) {
				time.Sleep(1200 * time.Millisecond)
				row, err := f.store.Task(t.Context(), id)
				requireNoError(t, err)
				qs, err := f.store.Questions(t.Context(), &id, nil)
				requireNoError(t, err)
				raw := f.call(t, "status", string(id))
				doc := value[map[string]json.RawMessage](t, raw)
				t.Logf("%s status=%s reason=%s q=%d checks=%s", kind, doc["status"], doc["reason"], len(qs), doc["checks"])
				return row, qs, doc
			}
			row, qs, doc := wait()
			if decision == "DENY" {
				if len(qs) != 0 || string(doc["reason"]) != `"FORBIDDEN"` {
					t.Fatalf("deny not clear: q=%d reason=%s", len(qs), doc["reason"])
				}
				return
			}
			if len(qs) != 1 {
				t.Fatalf("expected one question, got %d", len(qs))
			}
			f.call(t, "answer", string(qs[0].ID), "--task-id", string(id), "--answer", "approve")
			if kind == "git_publication" {
				for i := 0; i < 3; i++ {
					cmd := exec.CommandContext(t.Context(), f.bin, "--ato-cli-fixture", "resume", string(id), "--foreground")
					cmd.Dir = f.root
					_, _ = cmd.Output()
					time.Sleep(1200 * time.Millisecond)
					row, _ := f.store.Task(t.Context(), id)
					if row.Summary.State == "completed" {
						break
					}
					open := "open"
					qs, _ := f.store.Questions(t.Context(), &id, &open)
					if len(qs) == 0 {
						continue
					}
					f.call(t, "answer", string(qs[0].ID), "--task-id", string(id), "--answer", "approve")
				}
			} else {
				f.call(t, "resume", string(id), "--foreground")
			}
			// Host publication can settle after the resume reply. Wait for the
			// durable completion before asking status for a consistent snapshot.
			completion, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			waitFixtureCondition(t, completion, "approved task to complete", func() bool {
				current, err := f.store.Task(completion, id)
				requireNoError(t, err)
				return current.Summary.State == "completed"
			})
			cancel()
			row, qs, doc = wait()
			if row.Summary.State != "completed" {
				t.Fatalf("approved state=%s blocker=%v doc=%s", row.Summary.State, row.Summary.Blocker, doc)
			}
			data, err := os.ReadFile(filepath.Join(row.Worktree.Path, "worker.txt"))
			requireNoError(t, err)
			if string(data) != "worked\n" {
				t.Fatalf("worker reran: %q", data)
			}
			if kind == "host_check" {
				before := string(doc["checks"])
				f.call(t, "project", "recheck", string(id), "--checks-only")
				_, _, doc = wait()
				if string(doc["checks"]) == "" && before != "" {
					t.Logf("recheck display changed from %s", before)
				}
			}
		})
	}
}
