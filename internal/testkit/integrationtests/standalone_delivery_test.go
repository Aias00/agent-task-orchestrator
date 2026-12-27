package integrationtests

import (
	"context"
	"errors"
	"net/http"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

func TestStandaloneDeliveryFactsWorkbenchRunAndDisposition(t *testing.T) {
	r := newReviewRegression(t, nil, nil, func(worker map[string]any) {
		worker["acceptance"] = []map[string]any{
			{"id": "first", "kind": "command", "description": "First host check", "checks": [][]string{{"first"}}},
			{"id": "second", "kind": "command", "description": "Second host check", "checks": [][]string{{"second"}}},
		}
	})
	r.process.self = &ports.ProcessIdentity{PID: os.Getpid(), Birth: strings.Repeat("a", 64)}
	row := r.run(t, "completed", "")
	if row.Product == nil || row.Product.Commit != nil {
		t.Fatal("fixture must have a verified product with no recorded task commit")
	}

	r.cfg.ExecutionBoardEnabled = true
	r.cfg.AllowedOrigins = map[string]bool{taskBrowserFixtureOrigin: true}
	principal := r.cfg.Principals["fixture"]
	principal.Personal = true
	r.cfg.Principals[principal.Name] = principal
	r.gw.Backend.Ingress = r.journal
	must(t, r.journal.EnsureIngress(r.ctx))
	must(t, r.store.EnsureTimelineKeys())
	for _, a := range []ports.IngressAttempt{
		{ID: "fixture-cleanup", Principal: principal.Name, Authority: principal.Authority, Reason: ports.ErrProductChanged},
		{ID: "other-cleanup", Principal: "other", Authority: principal.Authority, Reason: ports.ErrBusy},
	} {
		a.Operation, a.TaskID, a.Outcome = ports.OpCleanup, taskOne, "failed"
		must(t, r.journal.StartIngress(r.ctx, a))
		must(t, r.journal.FinishIngress(r.ctx, a))
	}

	r.process.disposition = ports.ProcessExited
	archive := &deliveryArchiveFixture{pause: true}
	req := ports.WorktreeArchiveRequest{TaskID: taskOne, Confirm: true}
	if _, err := r.store.ArchiveWorktree(r.ctx, nil, req, archive); !errors.Is(err, errArchiveInterrupted) {
		t.Fatalf("fixture archive should leave a retained intent: %v", err)
	}

	h := r.handler()
	cookie := signInTaskBrowser(t, h, "/workbench/board/", principal.Token)
	taskURL := "/workbench/api/v1/tasks/" + string(taskOne)
	type projected struct {
		ports.StandaloneDelivery
		Task    ports.TaskID          `json:"task_id"`
		Cleanup *ports.IngressAttempt `json:"cleanup"`
	}
	read := func(run ports.RunID) projected {
		t.Helper()
		response := readTaskBrowser(h, taskURL+"/evidence?section=standalone_delivery&run_id="+string(run), cookie)
		res := decode[envelope.Result](t, response.Body.Bytes())
		requireReply(t, res, "")
		if response.Code != http.StatusOK || strings.Contains(string(res.Data), r.root) {
			t.Fatalf("invalid public response %d %s", response.Code, res.Data)
		}
		return decode[projected](t, res.Data)
	}

	pending := read(runOne)
	if pending.Disposition.State != "archiving" || pending.Disposition.Intent == nil || pending.Disposition.Event != nil {
		t.Fatalf("archive intent projected as settlement: %+v", pending.Disposition)
	}
	archive.pause = false
	_, err := r.store.ArchiveWorktree(r.ctx, nil, req, archive)
	must(t, err)
	before, err := r.store.Task(r.ctx, taskOne)
	must(t, err)
	facts := read(runOne)
	if facts.Task != taskOne || facts.Instance == "" || facts.Run == nil || facts.Run.ID != runOne ||
		facts.Run.Commit != nil || facts.Run.Product == nil || *facts.Run.Product != row.Product.ID ||
		facts.Run.Passed == nil || !*facts.Run.Passed || facts.Run.ChecksEvent == nil || facts.Run.ChecksAt == nil ||
		len(facts.Run.Criteria) != 2 || len(facts.Run.Checks) != 2 {
		t.Fatalf("wrong selected run evidence: %+v", facts.Run)
	}
	for _, check := range facts.Run.Checks {
		if check.State != "passed" || check.Receipt == "" || check.At == nil || check.Event == nil ||
			check.Product == nil || *check.Product != row.Product.ID {
			t.Fatalf("incomplete check receipt: %+v", check)
		}
	}
	if facts.Disposition.State != "archived" || facts.Disposition.Intent != nil || facts.Disposition.Event == nil ||
		facts.Disposition.Event.Kind != ports.WorktreeArchivedEvent || facts.Disposition.Event.At == nil ||
		facts.Cleanup == nil || facts.Cleanup.ID != "fixture-cleanup" || facts.Cleanup.Reason != ports.ErrProductChanged {
		t.Fatalf("lost archive or authorized cleanup history: %+v / %+v", facts.Disposition, facts.Cleanup)
	}
	if reread := read(runOne); !reflect.DeepEqual(facts, reread) {
		t.Fatal("refresh changed recorded delivery facts")
	}
	after, err := r.store.Task(r.ctx, taskOne)
	must(t, err)
	if after.Revision != before.Revision || after.Summary.State != "completed" || archive.moves != 1 {
		t.Fatal("reading delivery facts changed task state or moved the checkout")
	}
	otherRun := read(runTwo)
	if otherRun.Run != nil || !reflect.DeepEqual(otherRun.Disposition, facts.Disposition) {
		t.Fatalf("another run inherited run-bound evidence: %+v", otherRun)
	}
	eventURL := taskURL + "/trace?trace_version=1&event_id=" + strconv.FormatInt(int64(*facts.Run.ChecksEvent), 10) +
		"&source_instance=" + string(facts.TraceSource)
	trace := readTaskBrowser(h, eventURL, cookie)
	requireReply(t, decode[envelope.Result](t, trace.Body.Bytes()), "")

	req.Restore = true
	_, err = r.store.ArchiveWorktree(r.ctx, nil, req, archive)
	must(t, err)
	restored := read(runOne)
	if restored.Disposition.State != "present" || restored.Disposition.Event == nil ||
		restored.Disposition.Event.Kind != ports.WorktreeRestoredEvent || !reflect.DeepEqual(facts.Run, restored.Run) {
		t.Fatalf("restore did not update disposition independently: %+v", restored)
	}
}

var errArchiveInterrupted = errors.New("fixture interruption")

type deliveryArchiveFixture struct {
	pause bool
	moves int
}

func (*deliveryArchiveFixture) Prepare(context.Context, ports.Worktree) (ports.ArchiveLocation, error) {
	return ports.ArchiveLocation{Name: "fixture"}, nil
}

func (f *deliveryArchiveFixture) Archive(context.Context, ports.Worktree, ports.ArchiveLocation, bool) error {
	if f.pause {
		return errArchiveInterrupted
	}
	f.moves++
	return nil
}

func (*deliveryArchiveFixture) Restore(context.Context, ports.Worktree, ports.ArchiveLocation) error {
	return nil
}

func (*deliveryArchiveFixture) Path(_ ports.Worktree, location ports.ArchiveLocation) string {
	return location.Name
}
