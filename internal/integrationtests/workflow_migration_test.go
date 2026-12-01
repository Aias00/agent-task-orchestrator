package integrationtests

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
)

func updateWorkflowFixture(t *testing.T, p *sqlite.Parents, before ports.ParentSnapshot, update func(map[string]any)) ports.ParentSnapshot {
	t.Helper()
	fields := parentCheckpoint(t, before.Document)
	update(fields)
	after := before
	var err error
	after.Document, err = json.Marshal(fields)
	must(t, err)
	must(t, p.SaveTransition(t.Context(), ports.ParentTransition{Before: before, After: after}))
	current, err := p.Parent(t.Context(), before.Task.ID)
	must(t, err)
	return current
}

func TestWorkflowLegacyLayoutRemainsUntouched(t *testing.T) {
	f := newLocal(t)
	_, initial := seedParent(t, f)
	db, err := sql.Open("sqlite", sqlite.ParentPath(f.path))
	must(t, err)
	defer db.Close()
	_, err = db.ExecContext(f.ctx, `DROP TABLE workflow_tasks; DROP INDEX workflows_active; DROP INDEX workflows_status; ALTER TABLE workflows DROP COLUMN status; PRAGMA user_version=1`)
	must(t, err)
	for _, readonly := range []bool{true, false} {
		_, err := sqlite.OpenParents(f.ctx, f.path, contract.Codec{}, readonly)
		requireCode(t, err, ports.ErrUnsupportedVersion)
	}
	var id ports.TaskID
	var version int
	must(t, db.QueryRowContext(f.ctx, "PRAGMA user_version").Scan(&version))
	must(t, db.QueryRowContext(f.ctx, "SELECT id FROM workflows").Scan(&id))
	if version != 1 || id != initial.Task.ID {
		t.Fatalf("open rewrote historical row: version=%d id=%s", version, id)
	}
}

func TestWorkflowActivePagesKeepOutstandingStop(t *testing.T) {
	f := newLocal(t)
	p, initial := seedParent(t, f)
	var wanted []ports.TaskID
	for _, status := range []ports.TaskState{"queued", "running", "completed", "blocked", "waiting_input", "stopped"} {
		row := initial
		if status != "queued" {
			var err error
			row, err = p.CreateParent(f.ctx, ports.ParentAdmission{Definition: initial.Definition, Request: ports.RequestIntent{Caller: ports.Caller{Principal: "fixture"}, Operation: ports.OpSubmit, Key: ports.RequestKey(status), Digest: initial.Definition.Digest}})
			must(t, err)
		}
		updateWorkflowFixture(t, p, row, func(doc map[string]any) { doc["status"] = status })
		if status == "blocked" || status == "stopped" {
			must(t, p.RequestParentStop(f.ctx, row.Task.ID, row.Epoch))
		}
		if status == "queued" || status == "running" || status == "blocked" {
			wanted = append(wanted, row.Task.ID)
		}
	}
	slices.Sort(wanted)
	got, err := p.ActiveParents(f.ctx, nil, 100)
	must(t, err)
	history, err := p.LocalParentIDs(f.ctx)
	must(t, err)
	if !slices.Equal(got, wanted) || len(history) != 6 {
		t.Fatalf("active=%v history=%v want=%v", got, history, wanted)
	}
	var cursor *ports.TaskID
	for i, id := range wanted {
		page, err := p.ActiveParents(f.ctx, cursor, 1)
		must(t, err)
		if len(page) != 1 || page[0] != id {
			t.Fatalf("page=%v want=%s", page, id)
		}
		cursor = &page[0]
		if i == 0 {
			row, err := p.Parent(f.ctx, id)
			must(t, err)
			updateWorkflowFixture(t, p, row, func(doc map[string]any) { doc["status"] = "stopped" })
		}
	}
	page, err := p.ActiveParents(f.ctx, cursor, 1)
	must(t, err)
	if len(page) != 0 {
		t.Fatalf("cursor repeated a member: %v", page)
	}
}

type workflowCountWrites struct {
	ports.ParentAuthority
	writes int
}

func (c *workflowCountWrites) SaveTransition(ctx context.Context, ch ports.ParentTransition) error {
	c.writes++
	return c.ParentAuthority.SaveTransition(ctx, ch)
}

func TestWorkflowCompletedTickHasNoEffects(t *testing.T) {
	f := newLocal(t)
	p, initial := seedParent(t, f)
	// This is a persisted terminal checkpoint after the previous generation settled.
	before := updateWorkflowFixture(t, p, initial, func(doc map[string]any) {
		doc["status"] = "completed"
		for _, entry := range doc["nodes"].(map[string]any) {
			entry.(map[string]any)["state"] = "passed"
		}
	})
	counting := &workflowCountWrites{ParentAuthority: p}
	e := parent.Engine{Authority: counting, LocalLeases: p}
	// An attempt to reconcile or dispatch would require the intentionally absent child backend.
	must(t, e.TickLocal(f.ctx, initial.Task.ID))
	after, err := p.Parent(f.ctx, initial.Task.ID)
	must(t, err)
	if !slices.Equal(before.Document, after.Document) || counting.writes != 0 {
		t.Fatalf("terminal tick saved %d transitions", counting.writes)
	}
}
