package parent

import (
	"context"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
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
	e := &Engine{Authority: a, LocalLeases: a, Backend: backend, Integration: GitIntegration{Git: git}}
	if outbox != nil {
		e.Completion = func(ctx context.Context, p ports.ParentSnapshot) (string, error) {
			return enqueueCompletion(ctx, outbox, p)
		}
	}
	return e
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
	n, err := outbox.EnqueueNotice(ctx, ports.Notification{Kind: ports.NoticeParent, TaskID: p.Final.Task.ID, State: state,
		Target: session, Repository: p.Task.Repository, Origin: ports.SubmissionOrigin{Kind: kind, SessionID: session},
		DedupeKey: "task-completed:" + string(p.Task.ID) + ":" + string(commit),
		Body:      "ATO 父任务 " + string(p.Task.ID) + " 已通过最终验收。产物 " + string(commit)})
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
	repo, caller := a.Definition.Spec.Repo, a.Request.Caller
	var alias *ports.RepoAlias
	if repo.Alias != "" {
		alias = &repo.Alias
	} else if caller.Authority != ports.LocalAuthority || caller.Origin != ports.OriginCLI || caller.Principal != "@local" {
		return ports.SubmissionReceipt{}, contract.Error(ports.ErrForbidden, nil)
	}
	scope, err := s.Auth.Authorize(ctx, ports.AuthorityRequest{Caller: caller, Operation: ports.OpSubmit, Repo: alias})
	if err != nil {
		return ports.SubmissionReceipt{}, err
	}
	if scope.Principal != caller.Principal {
		return ports.SubmissionReceipt{}, contract.Error(ports.ErrForbidden, nil)
	}
	if alias != nil && (scope.Repo == nil || scope.Repo.Root != repo.Root || scope.Repo.Key != repo.Key) {
		return ports.SubmissionReceipt{}, contract.Error(ports.ErrBindingChanged, nil)
	}
	p, err := s.Authority.FindParentRequest(ctx, a.Request)
	if err != nil {
		return ports.SubmissionReceipt{}, err
	}
	if p == nil {
		created, err := s.Authority.CreateParent(ctx, a)
		if err != nil {
			return ports.SubmissionReceipt{}, err
		}
		p = &created
	}
	var children []ports.TaskBinding
	for _, ch := range p.Children {
		children = append(children, ch.Task)
	}
	return ports.SubmissionReceipt{Task: p.Task, Children: children, Final: &p.Final.Task}, nil
}
