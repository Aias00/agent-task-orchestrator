package integrationtests

import (
	"context"
	"net/http/httptest"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

// Let the SQLite material transaction commit, then interrupt its separate transport receipt.
type missingInputReceipt struct{ ports.RequestJournal }

func (j missingInputReceipt) FinishRequest(ctx context.Context, i ports.RequestIntent, d ports.JSONDocument) (ports.RequestRecord, error) {
	if i.Operation == ports.OpInputAdd {
		return ports.RequestRecord{}, contract.Error(ports.ErrRequestUnresolved, i.TaskID)
	}
	return j.RequestJournal.FinishRequest(ctx, i, d)
}

func TestReviewUncertainInput(t *testing.T) {
	for _, mode := range []string{"same-key", "changed-key-control", "same-key-after-completion"} {
		t.Run(mode, func(t *testing.T) {
			f := newLocal(t)
			f.seed(t, taskOne, "", f.repo)
			f.seed(t, taskTwo, "", f.repo)
			reader := f.cfg.Principals["fixture"]
			reader.Name, reader.Token, reader.Scopes = "reader", "read-only-fixture", map[ports.Scope]bool{ports.ScopeRead: true}
			f.cfg.Principals[reader.Name] = reader
			h := f.handler()
			path := "/api/v1/tasks/" + string(taskOne) + "/inputs"
			const body = `{"text":"Use the existing helper."}`
			post := func(key string) envelope.Result {
				return replyFrom(t, h, request(f.ctx, "POST", path, body, key))
			}
			f.app.Journal = missingInputReceipt{f.journal}
			response := httptest.NewRecorder()
			h.ServeHTTP(response, request(f.ctx, "POST", path, body, "request-1"))
			initial := decode[envelope.Result](t, response.Body.Bytes())
			requireReply(t, initial, ports.ErrRequestUnresolved)
			if status := response.Code; status != 409 {
				t.Fatalf("expected unresolved HTTP 409, got %d", status)
			}
			f.app.Journal = f.journal
			if mode == "same-key-after-completion" {
				fixtureSQL(t, f, "UPDATE tasks SET status='completed' WHERE id=?", taskOne)
				requireReply(t, replyFrom(t, h, request(f.ctx, "POST", path, `{"text":"Changed intent"}`, "request-1")), ports.ErrRequestConflict)
				requireReply(t, replyFrom(t, h, request(f.ctx, "POST", "/api/v1/tasks/"+string(taskTwo)+"/inputs", body, "request-1")), ports.ErrRequestConflict)
				unauthorized := request(f.ctx, "POST", path, body, "request-1")
				unauthorized.Header.Set("Authorization", "Bearer "+reader.Token)
				requireReply(t, replyFrom(t, h, unauthorized), ports.ErrForbidden)
				// A different authorized principal has no pending request with this key.
				other := f.cfg.Principals["fixture"]
				other.Name = "other"
				caller := auth.NetworkCaller(other, ports.OriginREST, ports.LocalAuthority)
				key := ports.RequestKey("request-1")
				_, err := f.app.InputAdd(auth.WithPrincipal(f.ctx, other), caller, ports.InputAddRequest{
					Mutation: ports.Mutation{Target: ports.TaskTarget{TaskID: taskOne}, Key: &key}, Text: "Use the existing helper.",
				})
				requireCode(t, err, ports.ErrInputTaskCompleted)
				f.app.RejectMaterial = func([]byte) bool { return true }
				requireReply(t, post("request-1"), ports.ErrInvalidEvidence)
				f.app.RejectMaterial = func([]byte) bool { return false }
			}
			key := "request-1"
			if mode == "changed-key-control" {
				key = "request-2"
			}
			replay := post(key)
			rows, err := f.store.StoredInputs(f.ctx, taskOne)
			must(t, err)
			pending, err := f.journal.UnresolvedRequests(f.ctx)
			must(t, err)
			t.Logf("retry ok=%v err=%v revisions=%d unresolved=%d", replay.OK, replay.Error, len(rows), len(pending))
			if mode == "changed-key-control" {
				// A changed key is a new logical append. The browser must reuse the original key.
				if !replay.OK || len(rows) != 2 || len(pending) != 1 {
					t.Fatal("changed-key control did not create a separate request")
				}
				return
			}
			if !replay.OK || len(rows) != 1 || len(pending) != 0 || decode[ports.InputRecord](t, replay.Data).ID != rows[0].ID {
				t.Fatal("same-key retry did not recover the original revision")
			}
			if mode == "same-key-after-completion" {
				requireReply(t, post("new-request"), ports.ErrInputTaskCompleted)
				otherRows, err := f.store.StoredInputs(f.ctx, taskTwo)
				must(t, err)
				if len(otherRows) != 0 {
					t.Fatalf("replay appended to a different task: %+v", otherRows)
				}
			}
		})
	}
}

func TestReviewTransportErrorMapping(t *testing.T) {
	for _, code := range []ports.ErrorCode{
		ports.ErrHostCheckHandoffPending, ports.ErrHostCheckCapabilityMissing, ports.ErrVerificationEnvironment,
		ports.ErrProviderExecutableMismatch, ports.ErrProviderProbeFailed, ports.ErrProviderProbeTimeout,
		ports.ErrHostPushFailed,
	} {
		t.Run(string(code), func(t *testing.T) {
			err := contract.Error(code, nil)
			result := envelope.FromError(err)
			http, exit, safe := envelope.HTTPStatus(result), envelope.ExitCode(result.Error.Code), envelope.SafeCode(result.Error.Code)
			if http != 409 || exit != 4 || safe != code || contract.HTTPStatus(err) != http || contract.ExitCode(err) != exit {
				t.Errorf("HTTP=%d CLI=%d safe=%s, want HTTP=409 CLI=4 safe=%s", http, exit, safe, code)
			}
		})
	}
}
