package integrationtests

import (
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"path/filepath"
	"testing"
)

func TestServiceScopedTaskAndQuestionVisibility(t *testing.T) {
	f := newLocal(t)
	other := ports.Repository{Alias: "hidden", Root: filepath.Join(f.root, "hidden"), Key: ports.RepoKey(filepath.Join(f.root, "hidden", ".git"))}
	f.queries.Repos["hidden"] = other
	f.seed(t, taskOne, runOne, f.repo)
	f.seed(t, taskTwo, runTwo, other)
	hidden, err := f.store.OpenQuestion(f.ctx, ports.Question{TaskID: taskTwo, Kind: "permission", Text: "Allow action?", Reason: "test"}, nil)
	must(t, err)
	bot := f.cfg.Principals["fixture"]
	bot.Scopes = map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeControl: true}
	human := auth.Principal{Name: "human", Scopes: map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeHuman: true}, Repos: bot.Repos, Authority: bot.Authority}
	call := func(p auth.Principal, op ports.Operation, args map[string]any) envelope.Result {
		return f.gw.Call(auth.WithPrincipal(f.ctx, p), auth.NetworkCaller(p, ports.OriginMCP, ports.LocalAuthority), op, args)
	}
	t.Run("runtime_and_task_evidence", func(t *testing.T) {
		requireReply(t, call(bot, ports.OpRuntimeStatus, map[string]any{}), ports.ErrForbidden)
		requireReply(t, call(bot, ports.OpRuntimeDrain, map[string]any{"mode": "drain", "request_id": "drain"}), ports.ErrForbidden)
		for _, section := range []string{"runtime", "usage", "incidents"} {
			requireReply(t, call(bot, ports.OpEvidence, map[string]any{"task_id": string(taskOne), "section": section}), "")
			requireReply(t, call(bot, ports.OpEvidence, map[string]any{"task_id": string(taskTwo), "section": section}), ports.ErrNotFound)
		}
	})
	t.Run("repository_and_question", func(t *testing.T) {
		repositories := call(bot, ports.OpRepositories, map[string]any{})
		requireReply(t, repositories, "")
		aliases := decode[struct {
			Repositories []struct{ Alias string } `json:"repositories"`
		}](t, repositories.Data)
		if len(aliases.Repositories) != 1 || aliases.Repositories[0].Alias != "demo" {
			t.Fatalf("visible repositories: %s", repositories.Data)
		}
		listed := call(bot, ports.OpList, map[string]any{})
		requireReply(t, listed, "")
		tasks := decode[struct {
			Tasks []struct {
				ID ports.TaskID `json:"task_id"`
			}
		}](t, listed.Data)
		if len(tasks.Tasks) != 1 || tasks.Tasks[0].ID != taskOne {
			t.Fatalf("visible tasks: %s", listed.Data)
		}
		for _, op := range []ports.Operation{ports.OpStatus, ports.OpDiff, ports.OpTrace, ports.OpInbox, ports.OpStop, ports.OpResume} {
			args := map[string]any{"task_id": string(taskTwo)}
			if op == ports.OpStop || op == ports.OpResume {
				args["request_id"] = "denied-" + string(op)
			}
			requireReply(t, call(bot, op, args), ports.ErrNotFound)
		}
		args := map[string]any{"task_id": string(taskOne), "question_id": string(hidden.ID), "answer": "yes", "request_id": "answer1"}
		requireReply(t, call(bot, ports.OpAnswer, args), ports.ErrForbidden)
		requireReply(t, call(human, ports.OpAnswer, args), ports.ErrNotFound)
		requireReply(t, call(bot, ports.OpList, map[string]any{"repo": "../other"}), ports.ErrNotFound)
		q, err := f.store.Question(f.ctx, hidden.ID)
		must(t, err)
		if q.State != "open" {
			t.Fatalf("foreign question was answered: %v", q.State)
		}
		runs, err := f.store.Runs(f.ctx, taskTwo)
		must(t, err)
		if len(runs) != 1 || runs[0].Binding.RunID != runTwo || runs[0].Stop {
			t.Fatalf("denied control changed runs: %+v", runs)
		}
	})
}
