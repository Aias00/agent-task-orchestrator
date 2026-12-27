package application

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
)

func TestServiceJournalIndependentConnections(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	t.Setenv("ATO_HOME", root)
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex"))
	path := filepath.Join(root, "requests.db")
	if err := sqlite.InitializeRequests(ctx, path); err != nil {
		t.Fatal(err)
	}
	open := func() *Local {
		r, err := sqlite.OpenRequests(ctx, path, contract.Codec{}, false)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { r.Close() })
		return &Local{Journal: r}
	}
	first, second := open(), open()
	key := ports.RequestKey("request-once")
	repo := ports.Repository{Alias: "demo", Root: root, Key: ports.RepoKey(filepath.Join(root, ".git"))}
	actor := ports.Caller{Origin: ports.OriginREST, Authority: ports.LocalAuthority, Principal: "test"}
	makeIntent := func(t *testing.T, key ports.RequestKey, actor ports.Caller) *ports.RequestIntent {
		t.Helper()
		intent, err := intentFor(actor, ports.OpStop, &key, map[string]any{"task_id": "fixture"}, &repo, nil)
		if err != nil {
			t.Fatal(err)
		}
		return intent
	}
	intent := makeIntent(t, key, actor)
	run := func(a *Local, i *ports.RequestIntent, pre func(context.Context) error, effect func(context.Context) (string, error)) (string, error) {
		return perform(ctx, a, i, pre, effect, nil, nil)
	}
	noEffect := func(context.Context) (string, error) { return "", errors.New("unexpected duplicate effect") }
	t.Run("prepare_does_not_hold_writer", func(t *testing.T) {
		value, err := run(first, intent, func(context.Context) error {
			db, err := sql.Open("sqlite", path)
			if err != nil {
				return err
			}
			defer db.Close()
			var mode string
			var rows int
			if err = db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
				return err
			}
			if err = db.QueryRowContext(ctx, "SELECT count(*) FROM requests").Scan(&rows); err != nil {
				return err
			}
			if mode != "wal" || rows != 0 {
				return errors.New("prepare already wrote an intent or lost WAL mode")
			}
			value, err := run(second, intent, nil, func(context.Context) (string, error) { return "independent winner", nil })
			if err == nil && value != "independent winner" {
				return errors.New("lost independent writer")
			}
			return err
		}, noEffect)
		if err != nil || value != "independent winner" {
			t.Fatalf("prepare replay: %q %v", value, err)
		}
	})
	t.Run("reservation_precedes_effect", func(t *testing.T) {
		i := makeIntent(t, "effect-key", actor)
		calls := 0
		value, err := run(first, i, nil, func(context.Context) (string, error) {
			calls++
			row, err := second.Journal.FindRequest(ctx, *i)
			if err != nil {
				return "", err
			}
			if row == nil || row.State != ports.EffectUnknown {
				return "", errors.New("effect began without unresolved intent")
			}
			_, err = run(second, i, nil, noEffect)
			var api *ports.APIError
			if !errors.As(err, &api) || api.Code != ports.ErrRequestUnresolved {
				return "", errors.New("duplicate was not unresolved")
			}
			return "finished", nil
		})
		if err != nil || calls != 1 || value != "finished" {
			t.Fatalf("first execution: calls=%d result=%q err=%v", calls, value, err)
		}
		value, err = run(open(), i, nil, noEffect)
		if err != nil || value != "finished" {
			t.Fatalf("persisted outcome: %q %v", value, err)
		}
	})
	t.Run("interrupted_intent_is_principal_scoped", func(t *testing.T) {
		i := makeIntent(t, "crash-key", actor)
		id := ports.TaskID("task-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
		i.TaskID = &id
		_, err := run(first, i, nil, func(context.Context) (string, error) { return "", errors.New("effect lost before completion") })
		var api *ports.APIError
		if !errors.As(err, &api) || api.Code != ports.ErrRequestUnresolved || api.TaskID == nil || *api.TaskID != id {
			t.Fatalf("interrupted effect: %v", err)
		}
		reopened := open()
		retry := makeIntent(t, "crash-key", actor)
		_, err = run(reopened, retry, nil, noEffect)
		if !errors.As(err, &api) || api.Code != ports.ErrRequestUnresolved || api.TaskID == nil || *api.TaskID != id {
			t.Fatalf("reopen: %v", err)
		}
		other := actor
		other.Principal = "independent"
		different := makeIntent(t, "crash-key", other)
		value, err := run(reopened, different, nil, func(context.Context) (string, error) { return "independent", nil })
		if err != nil || value != "independent" {
			t.Fatalf("principal collision: %q %v", value, err)
		}
	})
	for _, op := range []ports.Operation{ports.OpAnswer, ports.OpAccept} {
		t.Run(string(op)+"_retains_decision_rejection", func(t *testing.T) {
			intent := makeIntent(t, "decision-"+ports.RequestKey(op), actor)
			intent.Operation = op
			_, err := run(first, intent, nil, func(context.Context) (string, error) {
				return "", contract.Error(ports.ErrDecisionConflict, nil)
			})
			if contract.PublicError(err).Code != ports.ErrDecisionConflict {
				t.Fatalf("initial rejection: %v", err)
			}
			_, err = run(open(), intent, nil, func(context.Context) (string, error) {
				t.Fatal("retry reached the decision effect")
				return "", nil
			})
			if contract.PublicError(err).Code != ports.ErrDecisionConflict {
				t.Fatalf("replayed rejection: %v", err)
			}
		})
	}
}
