package host

import (
	"context"
	"errors"
	"path/filepath"

	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/credential"
	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

type TaskHistoryHost struct {
	app     application.TaskHistory
	queries LocalQueries
	store   *sqlite.Local
	parents *sqlite.Parents
	retire  application.TaskRetirement
	engine  *parent.Engine
	taskDB  string
}

func OpenTaskHistory(ctx context.Context, layout Layout, caller ports.Caller, readonly bool) (*TaskHistoryHost, error) {
	root, err := localArchiveRoot(layout, caller)
	if err != nil {
		return nil, err
	}
	db := filepath.Join(root, filepath.Base(layout.TasksDB))
	if exists, err := archiveLedger(db); err != nil {
		return nil, err
	} else if !exists {
		return nil, contract.Error(ports.ErrNotFound, nil)
	}
	codec := contract.Codec{Exec: platform.Executor{}, ATOHome: layout.Home}
	store, err := sqlite.OpenTaskHistoryLocal(ctx, db, codec, readonly, platform.Inspector{})
	if err != nil {
		return nil, err
	}
	h := &TaskHistoryHost{store: store, taskDB: db}
	trust := LocalTrust{Rows: store, WorkspaceDir: filepath.Join(root, "task-workspaces")}
	git := &gitops.Repository{
		WorktreesDir: filepath.Join(root, "worktrees"), LocalStorage: localWorktreeStorage(root),
		ArtifactsDir: filepath.Join(root, "artifacts"), CanonicalJSON: codec.CanonicalJSON,
		FrozenSpec: func(ctx context.Context, b ports.TaskBinding) (ports.FrozenSpec, error) {
			row, err := store.Task(ctx, b.ID)
			return row.Spec, err
		},
	}
	var parentCommands *application.ParentCommands
	if exists, err := archiveLedger(sqlite.ParentPath(db)); err != nil {
		return nil, errors.Join(err, h.Close())
	} else if exists {
		h.parents, err = sqlite.OpenTaskHistoryParents(ctx, db, codec, readonly)
		if err != nil {
			return nil, errors.Join(err, h.Close())
		}
		trust.Parents = h.parents
		parentCommands = &application.ParentCommands{Service: parent.Service{Authority: h.parents, Auth: trust}}
		h.engine = parent.NewLocalEngine(h.parents, parent.LocalBackend{Store: store, Git: git}, git, nil)
	}
	h.app = application.TaskHistory{Auth: trust, Record: store.RecordTaskHistory}
	h.queries = LocalQueries{Auth: trust, Store: store, Parent: parentCommands, Git: git}
	h.retire = application.TaskRetirement{Store: store, Git: git, CheckUse: platform.CheckCheckoutUse}
	return h, nil
}

func (h *TaskHistoryHost) Close() error {
	if h.parents != nil {
		return errors.Join(h.parents.Close(), h.store.Close())
	}
	return h.store.Close()
}

func (h *TaskHistoryHost) Apply(ctx context.Context, c ports.Caller, req ports.TaskHistoryRequest) (ports.TaskHistoryReceipt, error) {
	return h.app.Apply(ctx, c, req)
}

func (h *TaskHistoryHost) TaskHistory(ctx context.Context, c ports.Caller, id ports.TaskID, page ports.InputPage) (ports.TaskHistoryPage, error) {
	return h.queries.TaskHistory(ctx, c, id, page)
}

func (h *TaskHistoryHost) TaskGoal(ctx context.Context, c ports.Caller, id ports.TaskID) (ports.TaskGoalView, error) {
	return h.queries.TaskGoal(ctx, c, id)
}

func (h *TaskHistoryHost) Retire(ctx context.Context, caller ports.Caller, id ports.TaskID, proof ports.TaskRetirementConfirmation) ([]ports.TaskRetirementItem, error) {
	if proof.Actor != caller.Principal || !task.ValidHistoryReason(proof.Reason) || credential.Contains(proof.Reason) ||
		proof.Token != "" && !contract.ValidSHA(proof.Token) {
		return nil, contract.Error(ports.ErrUsage, nil)
	}
	b, err := h.app.LocalBinding(ctx, caller, ports.OpCleanup, id)
	if err != nil {
		return nil, err
	}
	if b.Kind == ports.StandaloneTask {
		row, err := h.store.Task(ctx, id)
		if err != nil {
			return nil, err
		}
		if row.Origin.Kind == "cluster_host_git" || row.Origin.Kind == "cluster" {
			return nil, contract.Error(ports.ErrClusterTaskConfigRequired, nil)
		}
		item, err := h.retire.Standalone(ctx, row, proof)
		if err != nil {
			return nil, retirementError(err, id)
		}
		if item.Action == "removed" {
			current, err := h.store.Task(ctx, id)
			if err != nil {
				return nil, err
			}
			_, _, item.Audit, err = h.store.TaskRetirementState(ctx, current, proof)
			if err != nil {
				return nil, err
			}
			if item.Audit == nil {
				return nil, contract.Error(ports.ErrBindingChanged, &id)
			}
		}
		return []ports.TaskRetirementItem{item}, nil
	}

	parentID, member := id, ports.TaskID("")
	if b.ParentID != nil {
		parentID, member = *b.ParentID, id
	}
	var report ports.ParentCleanupReport
	effect := func() error {
		report, err = h.engine.RetireHistoryCheckout(ctx, parentID, member, proof, platform.CheckCheckoutUse)
		return err
	}
	if proof.Token != "" {
		err = sqlite.WithParentCleanupSchemas(ctx, h.taskDB, effect)
	} else {
		err = effect()
	}
	if err != nil {
		reason := ports.RetirementReason(err)
		if proof.Token == "" && ctx.Err() == nil {
			return []ports.TaskRetirementItem{{Task: id, Action: "keep", Reason: reason}}, nil
		}
		return nil, retirementError(err, id)
	}
	items := make([]ports.TaskRetirementItem, 0, len(report.Worktrees))
	for _, entry := range report.Worktrees {
		item := ports.TaskRetirementItem{Task: entry.Task, Checkout: entry.ID, Action: entry.Action, Token: entry.RetirementToken}
		if entry.Reason != "" {
			item.Reason = safeRetirementCode(entry.Reason)
		}
		switch item.Action {
		case "archive_and_remove":
			item.Action = "remove"
		case "removed":
			item.Token = ""
			if proof.Token != "" && entry.HistoryRetirement != nil && *entry.HistoryRetirement == proof {
				receipt, err := h.store.RecordParentRetirement(ctx, entry.Task, proof)
				if err != nil {
					return nil, err
				}
				item.Audit = &receipt
			}
		}
		if item.Action == "keep" || item.Action == "retry" {
			item.Token = ""
		}
		items = append(items, item)
	}
	if len(items) == 0 {
		items = append(items, ports.TaskRetirementItem{Task: id, Action: "keep", Reason: "no_bound_checkout"})
	}
	return items, nil
}

func safeRetirementCode(reason string) string {
	for _, r := range reason {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_') {
			return "checkout_safety_unverified"
		}
	}
	return reason
}

func retirementError(err error, task ports.TaskID) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	code := contract.PublicError(err).Code
	return &ports.APIError{Code: code, TaskID: &task, Message: ports.RetirementReason(err)}
}

func (h *TaskHistoryHost) Prune(ctx context.Context, caller ports.Caller, cursor *ports.TaskID, limit int) (ports.TaskRetirementPage, error) {
	out := ports.TaskRetirementPage{Items: []ports.TaskRetirementItem{}}
	if caller.Principal != "@local" || caller.Origin != ports.OriginCLI || caller.Authority != ports.LocalAuthority {
		return out, contract.Error(ports.ErrForbidden, nil)
	}
	if limit < 1 || limit > 100 {
		return out, contract.Error(ports.ErrUsage, nil)
	}
	page, err := h.queries.List(ctx, caller, ports.ListRequest{HistoryView: ports.HistoryAll, Cursor: cursor, Limit: &limit})
	if err != nil {
		return out, err
	}
	for _, row := range page.Tasks {
		id := row.Task.ID
		// Each member is independently addressed in this page. A root is
		// a grouping row, so preview its checkouts only once via the members.
		if row.Task.Kind == ports.ParentTask {
			out.Items = append(out.Items, ports.TaskRetirementItem{Task: id, Action: "keep", Reason: "parent_has_no_separate_checkout"})
			continue
		}
		items, err := h.Retire(ctx, caller, id, ports.TaskRetirementConfirmation{Actor: caller.Principal, Reason: "operator retirement"})
		if err != nil {
			if ctx.Err() != nil {
				return out, ctx.Err()
			}
			out.Items = append(out.Items, ports.TaskRetirementItem{Task: id, Action: "keep", Reason: ports.RetirementReason(err)})
			continue
		}
		for _, item := range items {
			item.Token = ""
			out.Items = append(out.Items, item)
		}
	}
	out.NextCursor = page.NextCursor
	return out, nil
}
