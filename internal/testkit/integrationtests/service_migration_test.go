package integrationtests

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func TestMCPInlineAdmissionBeforeEffects(t *testing.T) {
	f := newLocal(t)
	_, raw := configureAdmission(t, f)
	worktrees := &fixtureWorktrees{root: f.root}
	f.app.Worktrees = worktrees
	launches := 0
	f.app.Launcher = launchFunc{launch: func(_ context.Context, p ports.RunPreparation) (ports.LaunchReceipt, error) {
		launches++
		f.claim(t, p.Task.ID, p.RunID)
		return ports.LaunchReceipt{State: ports.EffectApplied}, nil
	}}
	readSpec := func() map[string]any {
		t.Helper()
		var s map[string]any
		decoder := json.NewDecoder(strings.NewReader(string(raw)))
		decoder.UseNumber()
		must(t, decoder.Decode(&s))
		return s
	}
	call := func(op ports.Operation, s map[string]any) envelope.Result {
		a := map[string]any{"repo": "demo", "spec": s}
		if op == ports.OpSubmit {
			a["request_id"] = "same-key"
		}
		return serviceMCPCall(t, f, string(op), a)
	}
	assertClean := func(t *testing.T) {
		t.Helper()
		db := openSQLite(t, sqlite.RequestPath(f.path))
		defer db.Close()
		var count int
		must(t, db.QueryRowContext(f.ctx, "SELECT COUNT(*) FROM requests").Scan(&count))
		tasks, err := f.store.Tasks(f.ctx, nil)
		must(t, err)
		if len(tasks) != 0 || count != 0 || launches != 0 || worktrees.creates != 0 {
			t.Fatalf("validation left %d tasks, %d requests, %d launches, %d worktrees", len(tasks), count, launches, worktrees.creates)
		}
	}
	f.app.Origin = host.SubmissionOrigin
	t.Setenv("ATO_SUBMISSION_KIND", "codex")
	t.Setenv("CODEX_THREAD_ID", session)
	t.Run("invalid_spec_leaves_no_effects", func(t *testing.T) {
		s := readSpec()
		delete(s["worker_contract"].(map[string]any), "acceptance")
		requireReply(t, call(ports.OpSubmit, s), ports.ErrInvalidSpec)
		s = readSpec()
		s["repo"] = f.repo.Root
		requireReply(t, call(ports.OpSubmit, s), ports.ErrInvalidRepo)
		assertClean(t)
	})
	t.Run("invalid_timeout_keeps_key_reusable", func(t *testing.T) {
		for _, key := range []string{"worker_contract", "reviewer"} {
			s := readSpec()
			s[key].(map[string]any)["timeout_seconds"] = "fixture-token"
			for _, op := range []ports.Operation{ports.OpValidate, ports.OpSubmit} {
				reply := call(op, s)
				requireReply(t, reply, ports.ErrInvalidSpec)
				if strings.Contains(reply.Error.Message, "fixture-token") {
					t.Fatal("validation disclosed a credential")
				}
			}
		}
		assertClean(t)
		receipt := call(ports.OpSubmit, readSpec())
		requireReply(t, receipt, "")
		public := decode[struct {
			ID ports.TaskID `json:"task_id"`
		}](t, receipt.Data)
		row, err := f.store.Task(f.ctx, public.ID)
		must(t, err)
		if launches != 1 || worktrees.creates != 1 || row.Origin.Kind != "mcp" || row.Origin.SessionID != nil {
			t.Fatalf("retry launched %d times, worktrees %d, origin %+v", launches, worktrees.creates, row.Origin)
		}
	})
}
