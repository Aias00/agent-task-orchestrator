package parent

import (
	"context"
	"path/filepath"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task/notice"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

type LocalAuthority interface {
	ports.ParentAuthority
	ports.ParentLeaseAuthority
	LocalLaunchAuthority
}

type CompletionOutbox interface {
	EnqueueNotice(context.Context, ports.Notification) (ports.Notification, error)
}

func NewLocalEngine(a LocalAuthority, backend LocalBackend, git *gitops.Repository, outbox CompletionOutbox) *Engine {
	backend.LaunchAuthority = a
	e := &Engine{Authority: a, LocalLeases: a, Backend: backend, Integration: GitIntegration{Git: git}, repair: newConflictRepair(git)}
	e.Resources.Local, _ = backend.Store.(localDiagnosticReader)
	if outbox != nil {
		e.Completion = func(ctx context.Context, p ports.ParentSnapshot) (string, error) {
			return enqueueCompletion(ctx, outbox, p)
		}
	}
	return e
}

func (b LocalBackend) waitingForStopRecovery(ctx context.Context, ex ports.ChildExecution) bool {
	return b.boundStopRecoveryRun(ctx, ex) != nil
}

func (b LocalBackend) boundStopRecoveryRun(ctx context.Context, ex ports.ChildExecution) *ports.RunRecord {
	store, ok := b.Store.(interface {
		ReadStopRecoveryTarget(context.Context, ports.TaskID) (ports.TaskRecord, *ports.RunRecord, bool, error)
	})
	if !ok {
		return nil
	}
	t, run, pending, err := store.ReadStopRecoveryTarget(ctx, ex.Child.Task.ID)
	// Inspection can still report the original blocker after its dispatch
	// resolves, if something else keeps the runtime from becoming idle.
	if err != nil || !pending || !stopRecoveryRun(run) ||
		t.Summary.State != "blocked" || t.Summary.Blocker == nil || *t.Summary.Blocker != ports.ErrExecutionUnknown {
		return nil
	}
	// Match the physical generation and spec before applying the logical
	// run binding, as QueryChild does for a resumed run.
	repo := t.Summary.Task.Repository
	if t.Summary.Task.ID != ex.Child.Task.ID || t.Origin.Kind != "child_task" || t.Worktree == nil ||
		repo.Key != ex.Frozen.Repo.Key || repo.Key != ex.Child.Task.Repository.Key || repo.Root != ex.Child.Task.Repository.Root ||
		filepath.Base(t.Worktree.Path) != string(generationCheckout(ex, ex.Child.Generation)) ||
		(ex.Manifest.Base != "" && t.Spec.Digest != ex.Frozen.Digest) {
		return nil
	}
	bound := *run
	bound.Binding.Task = ex.Child.Task
	if !reportBinds(ex, ports.ChildReport{Run: &bound}) {
		return nil
	}
	return &bound
}

func enqueueCompletion(ctx context.Context, outbox CompletionOutbox, p ports.ParentSnapshot) (string, error) {
	if p.Stop || p.Status != "notifying" || p.Final.Artifact == nil || p.Final.State != "passed" {
		return "", contract.Error(ports.ErrProductChanged, &p.Task.ID)
	}
	fields, err := record.Decode[record.Object](string(p.Document))
	if err != nil {
		return "", err
	}
	origin := record.Get[[]ports.JSONDocument](fields, "origin")
	var kind string
	var session *string
	if len(origin) == 2 {
		o := record.Object{"kind": origin[0], "session": origin[1]}
		kind = record.Get[string](o, "kind")
		session = record.Get[*string](o, "session")
	}
	state := ports.NoticeUnsupported
	if kind == "codex" && session != nil && *session != "" {
		state = ports.NoticePending
	}
	commit := p.Final.Artifact.Commit
	outcome := notice.ParentOutcome(p, ports.NoticeOutcome{})
	if reader, ok := outbox.(interface {
		ParentCompletionOutcome(context.Context, ports.ParentSnapshot) (ports.NoticeOutcome, error)
	}); ok {
		outcome, err = reader.ParentCompletionOutcome(ctx, p)
		if err != nil {
			return "", err
		}
	}
	n, err := outbox.EnqueueNotice(ctx, ports.Notification{Kind: ports.NoticeParent, TaskID: p.Final.Task.ID, State: state,
		Target: session, Repository: p.Task.Repository, Origin: ports.SubmissionOrigin{Kind: kind, SessionID: session},
		DedupeKey: "task-completed:" + string(p.Task.ID) + ":" + string(commit),
		Body:      "ATO " + notice.Outcome(outcome) + "\n用 ato status " + string(p.Task.ID) + " 查看父任务产物和各阶段验收回执。"})
	return string(n.ID), err
}

// RunLocal services active parent tasks. Per-parent leases serialize drivers;
// one busy parent cannot hold the loop.
func (e *Engine) RunLocal(ctx context.Context, interval time.Duration, onError func(error)) error {
	if interval <= 0 || onError == nil || e.LocalLeases == nil {
		return contract.Error(ports.ErrUsage, nil)
	}
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			var cursor *ports.TaskID
			for ctx.Err() == nil {
				ids, err := e.Authority.ActiveParents(ctx, cursor, 100)
				if err != nil {
					onError(err)
					break
				}
				for _, id := range ids {
					if ctx.Err() != nil {
						return ctx.Err()
					}
					if err = e.TickLocal(ctx, id); err != nil && code(err) != ports.ErrBusy && ctx.Err() == nil {
						onError(err)
					}
				}
				if len(ids) < 100 {
					break
				}
				next := ids[len(ids)-1]
				if cursor != nil && next <= *cursor {
					onError(contract.Error(ports.ErrStateCorrupt, nil))
					break
				}
				cursor = &next
			}
			timer.Reset(interval)
		}
	}
}

func (s Service) Submit(ctx context.Context, a ports.ParentAdmission) (ports.SubmissionReceipt, error) {
	request := ports.AuthorityRequest{Caller: a.Request.Caller, Operation: ports.OpSubmit}
	if a.Definition.Spec.Repo.Alias != "" {
		request.Repo = &a.Definition.Spec.Repo.Alias
	} else if a.Request.Caller.Authority != ports.LocalAuthority || a.Request.Caller.Origin != ports.OriginCLI ||
		a.Request.Caller.Principal != "@local" {
		return ports.SubmissionReceipt{}, contract.Error(ports.ErrForbidden, nil)
	}
	scope, err := s.Auth.Authorize(ctx, request)
	if err != nil {
		return ports.SubmissionReceipt{}, err
	}
	if scope.Principal != a.Request.Caller.Principal {
		return ports.SubmissionReceipt{}, contract.Error(ports.ErrForbidden, nil)
	}
	if request.Repo != nil && (scope.Repo == nil || scope.Repo.Root != a.Definition.Spec.Repo.Root ||
		scope.Repo.Key != a.Definition.Spec.Repo.Key) {
		return ports.SubmissionReceipt{}, contract.Error(ports.ErrBindingChanged, nil)
	}
	contract.NoteIntent(ctx, a.Request)
	p, err := s.Authority.FindParentRequest(ctx, a.Request)
	if err != nil {
		return ports.SubmissionReceipt{}, err
	}
	if p != nil {
		if attempt := ports.Ingress(ctx); attempt != nil {
			attempt.Duplicate = true
		}
	}
	if p == nil {
		created, err := s.Authority.CreateParent(ctx, a)
		if err != nil {
			return ports.SubmissionReceipt{}, err
		}
		p = &created
	}
	ports.BindIngress(ctx, p.Task, nil, nil)
	return SubmissionReceipt(*p), nil
}

func SubmissionReceipt(p ports.ParentSnapshot) ports.SubmissionReceipt {
	children := make([]ports.TaskBinding, 0, len(p.Children))
	for _, ch := range p.Children {
		children = append(children, ch.Task)
	}
	return ports.SubmissionReceipt{Task: p.Task, Children: children, Final: &p.Final.Task}
}
