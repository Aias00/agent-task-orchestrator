package host

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
)

type localInboxAuth struct {
	binding ports.TaskBinding
}

func (a localInboxAuth) Authorize(_ context.Context, _ ports.AuthorityRequest) (ports.AuthorizedScope, error) {
	return ports.AuthorizedScope{Task: &a.binding}, nil
}

type localInboxParents struct {
	ports.ParentAuthority
	snap ports.ParentSnapshot
}

func (p *localInboxParents) Parent(context.Context, ports.TaskID) (ports.ParentSnapshot, error) {
	return p.snap, nil
}

func TestLocalQueriesInboxCurrentOnlySuppressesClosedMemberStates(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "ato.db")
	if err := sqlite.InitializeLocal(ctx, dbPath); err != nil {
		t.Fatal(err)
	}
	store, err := sqlite.OpenLocal(ctx, dbPath, contract.Codec{}, "local", false)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	parentID := ports.TaskID("task-00000000000000000000000000000101")
	memberID := ports.TaskID("task-00000000000000000000000000000102")
	finalID := ports.TaskID("task-00000000000000000000000000000103")
	runID := ports.RunID("run-00000000000000000000000000000101")
	repo := ports.Repository{Alias: "demo", Key: "repo-demo", Root: t.TempDir()}
	spec := ports.FrozenSpec{
		Document: json.RawMessage(`{"goal":"demo"}`),
		Digest:   ports.SHA256("1111111111111111111111111111111111111111111111111111111111111111"),
		Base:     ports.GitOID("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"),
	}
	memberBinding := ports.TaskBinding{ID: memberID, Kind: ports.ChildTask, ChildName: "step", ParentID: &parentID, Repository: repo}
	if _, err := store.CreateTask(ctx, ports.TaskCreation{Task: ports.TaskRecord{
		Summary: ports.TaskSummary{Task: memberBinding, State: "waiting_input"},
		Spec:    spec,
	}}); err != nil {
		t.Fatal(err)
	}
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer rawDB.Close()
	if _, err := rawDB.ExecContext(ctx, "INSERT INTO runs(id,task_id,kind,phase,created_at) VALUES(?,?,'initial','running',1)", runID, memberID); err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.ExecContext(ctx, "UPDATE tasks SET active_run_id=? WHERE id=?", runID, memberID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.OpenQuestion(ctx, ports.Question{
		TaskID: memberID, RunID: &runID, Kind: "question", Text: "SYNTHETIC_MEMBER_QUESTION",
	}, nil); err != nil {
		t.Fatal(err)
	}

	parents := &localInboxParents{
		snap: ports.ParentSnapshot{
			Task:   ports.TaskBinding{ID: parentID, Kind: ports.ParentTask, Repository: repo},
			Status: "waiting_input",
			Children: []ports.ChildSnapshot{{
				Task:  memberBinding,
				State: "waiting_input",
				RunID: &runID,
			}},
			Final: ports.ChildSnapshot{
				Task:  ports.TaskBinding{ID: finalID, Kind: ports.FinalTask, ChildName: "__final__", ParentID: &parentID, Repository: repo},
				State: "queued",
			},
		},
	}
	queries := &LocalQueries{
		Store:  store,
		Parent: &application.ParentCommands{Service: parent.Service{Authority: parents, Auth: localInboxAuth{binding: parents.snap.Task}}},
		Auth:   localInboxAuth{binding: parents.snap.Task},
	}
	caller := ports.Caller{Principal: "alice", Origin: ports.OriginREST, Authority: ports.LocalAuthority}
	target := &ports.TaskTarget{TaskID: parentID, ChildTaskID: &memberID}

	open, err := queries.Inbox(ctx, caller, ports.InboxRequest{Target: target, CurrentOnly: true})
	if err != nil || len(open.Items) != 1 {
		t.Fatalf("active waiting_input member missing question: %+v, %v", open, err)
	}
	for _, mst := range []string{"stopped", "cancelled", "passed", "awaiting_acceptance", "invalidating", "invalidated", "resetting"} {
		parents.snap.Children[0].State = mst
		page, err := queries.Inbox(ctx, caller, ports.InboxRequest{Target: target, CurrentOnly: true})
		if err != nil || len(page.Items) != 0 {
			t.Fatalf("closed/reconciling member state %s leaked question: %+v, %v", mst, page, err)
		}
	}
	parents.snap.Children[0].State = "waiting_input"
	for _, pst := range []ports.TaskState{"stopped", "cancelled", "completed", "notifying"} {
		parents.snap.Status = pst
		page, err := queries.Inbox(ctx, caller, ports.InboxRequest{Target: target, CurrentOnly: true})
		if err != nil || len(page.Items) != 0 {
			t.Fatalf("closed parent state %s leaked question: %+v, %v", pst, page, err)
		}
	}
}
