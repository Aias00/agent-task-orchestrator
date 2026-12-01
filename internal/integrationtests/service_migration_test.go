package integrationtests

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

func TestMCPInlineAdmissionBeforeEffects(t *testing.T) {
	f := newLocal(t)
	_, raw := configureAdmission(t, f)
	principal := f.cfg.Principals["fixture"]
	ctx := auth.WithPrincipal(f.ctx, principal)
	caller := auth.NetworkCaller(principal, ports.OriginMCP, ports.LocalAuthority)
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
		return f.gw.Call(ctx, caller, op, a)
	}
	assertClean := func(t *testing.T) {
		t.Helper()
		db, err := sql.Open("sqlite", sqlite.RequestPath(f.path))
		must(t, err)
		defer db.Close()
		var count int
		must(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM requests").Scan(&count))
		tasks, err := f.store.Tasks(ctx, nil)
		must(t, err)
		if len(tasks) != 0 || count != 0 || launches != 0 || worktrees.creates != 0 {
			t.Fatalf("validation left %d tasks, %d requests, %d launches, %d worktrees", len(tasks), count, launches, worktrees.creates)
		}
	}
	t.Run("required_fields_and_authority", func(t *testing.T) {
		for _, field := range []string{"objective", "scope", "authorization", "acceptance"} {
			s := readSpec()
			delete(s["worker_contract"].(map[string]any), field)
			requireReply(t, call(ports.OpSubmit, s), ports.ErrInvalidSpec)
		}
		s := readSpec()
		s["repo"] = f.repo.Root
		requireReply(t, call(ports.OpSubmit, s), ports.ErrInvalidRepo)
		s = readSpec()
		s["worker_contract"].(map[string]any)["permissions"] = map[string]any{"writable_roots": []any{f.root}}
		requireReply(t, call(ports.OpSubmit, s), ports.ErrForbidden)
		assertClean(t)
	})
	t.Run("invalid_timeout_keeps_key_reusable", func(t *testing.T) {
		for _, key := range []string{"worker_contract", "reviewer"} {
			for _, v := range []any{nil, false, true, -1, json.Number("9223372036854775808"), "120", json.Number("120.0"), []any{}, map[string]any{}, "fixture-token"} {
				s := readSpec()
				s[key].(map[string]any)["timeout_seconds"] = v
				for _, op := range []ports.Operation{ports.OpValidate, ports.OpSubmit} {
					reply := call(op, s)
					requireReply(t, reply, ports.ErrInvalidSpec)
					if strings.Contains(reply.Error.Message, "fixture-token") {
						t.Fatal("validation disclosed a credential")
					}
				}
			}
		}
		assertClean(t)
		receipt := call(ports.OpSubmit, readSpec())
		requireReply(t, receipt, "")
		public := decode[struct {
			ID ports.TaskID `json:"task_id"`
		}](t, receipt.Data)
		row, err := f.store.Task(ctx, public.ID)
		must(t, err)
		if launches != 1 || worktrees.creates != 1 || row.Spec.Contract.LegacyTimeoutSeconds != nil || row.Origin.Kind != "mcp" || row.Origin.SessionID != nil {
			t.Fatalf("retry launched %d times, worktrees %d, timeout %v, origin %+v", launches, worktrees.creates, row.Spec.Contract.LegacyTimeoutSeconds, row.Origin)
		}
	})
}
