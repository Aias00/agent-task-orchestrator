package cluster

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

type actionItemView struct {
	targets []actionItemTarget
	items   []ports.ActionItem
	gaps    []ports.ActionItemGap
	nodes   map[ports.NodeID]ports.NodeObservation
	links   map[ports.NodeBinding]bool
	now     time.Time
}

type actionItemTarget struct {
	task            ports.TaskBinding
	repo            ports.RepoAlias
	node            ports.NodeBinding
	observation     ports.ActionObservation
	gap             string
	manual, unknown bool
	unknownID       string
}

func (s Service) ActionItems(ctx context.Context, c ports.Caller, req ports.ActionItemsRequest) (out ports.ActionItemsPage, err error) {
	if _, err := s.authorize(ctx, c, ports.OpActionItems, nil, req.Repo, req.Node); err != nil {
		return out, err
	}
	nodes, err := s.Authority.NodeInventory(ctx)
	if err != nil {
		return out, err
	}
	view := actionItemView{nodes: make(map[ports.NodeID]ports.NodeObservation, len(nodes)), links: map[ports.NodeBinding]bool{}, now: time.Now()}
	if req.Repo != nil && req.Node == nil {
		allowed := false
		for _, n := range nodes {
			if !slices.Contains(n.Repositories, *req.Repo) {
				continue
			}
			_, err = s.authorize(ctx, c, ports.OpActionItems, nil, req.Repo, &n.Binding.Node)
			if err == nil {
				allowed = true
				break
			}
			if !missing(err) {
				return out, err
			}
		}
		if !allowed {
			return out, contract.Error(ports.ErrNotFound, nil)
		}
	}
	for _, n := range nodes {
		view.nodes[n.Binding.Node] = n
	}
	if req.ParentID != nil {
		err = s.parentActionItems(ctx, c, req, &view, *req.ParentID)
	} else {
		err = s.allActionItems(ctx, c, req, &view)
	}
	if err != nil {
		return out, err
	}
	s.finishActionItems(ctx, &view)
	if access, board := auth.BoardAccessFrom(ctx); board && !access.Answer {
		// Personal inbox pages contain only questions the user can answer.
		view.items = nil
	} else if req.QuestionsOnly {
		view.items, err = task.AnswerableActionItems(view.items, func(id ports.TaskID) (bool, error) {
			_, err := s.authorize(ctx, c, ports.OpAnswer, &ports.TaskTarget{TaskID: id}, req.Repo, req.Node)
			if missing(err) || errorCode(err) == ports.ErrForbidden {
				return false, nil
			}
			return err == nil, err
		})
		if err != nil {
			return out, err
		}
	}
	if err := ctx.Err(); err != nil {
		return out, err
	}
	key := auth.ActionItemsCursorKey(ctx, c, "ato-cluster-action-items")
	if grants, ok := s.Auth.(Grants); ok {
		grant := grants.Principals[c.Principal]
		if req.IncludeViewDigest {
			// Include effective managed-repository grants even when the
			// newly visible namespace currently contributes no items.
			grant, err = grants.principalGrant(ctx, c.Principal)
			if err != nil {
				return out, err
			}
		}
		p, err := json.Marshal(grant)
		if err != nil {
			return out, err
		}
		key += "\x00" + string(p)
	}
	return task.PageActionItems(c, key, req, view.items, view.gaps)
}

func (s Service) allActionItems(ctx context.Context, c ports.Caller, req ports.ActionItemsRequest, view *actionItemView) error {
	const batch = 100
	step := batch
	var cursor *ports.TaskID
	for {
		rows, err := s.Authority.ClusterTasks(ctx, ports.ListRequest{Repo: req.Repo, Node: req.Node, Limit: &step, Cursor: cursor})
		if err != nil {
			return err
		}
		for _, row := range rows {
			id := row.Task.ID
			cursor = &id
			_, err = s.authorize(ctx, c, ports.OpActionItems, &ports.TaskTarget{TaskID: id}, &row.Placement.Repo, &row.Placement.Node.Node)
			if missing(err) {
				continue
			}
			if err != nil {
				return err
			}
			if err = s.standaloneActionItems(ctx, view, row); err != nil {
				return err
			}
		}
		if len(rows) < batch {
			break
		}
	}
	if s.Index == nil {
		return contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	cursor = nil
	for {
		ids, err := s.Index.ParentIDs(ctx, cursor, batch)
		if err != nil {
			return err
		}
		for _, id := range ids {
			id := id
			cursor = &id
			if err := s.parentActionItems(ctx, c, req, view, id); err != nil && !missing(err) {
				return err
			}
		}
		if len(ids) < batch {
			return nil
		}
	}
}

type standaloneActionCheckpoint struct {
	NoticeEvidence json.RawMessage  `json:"notice_evidence,omitempty"`
	Status         string           `json:"status"`
	Reason         *ports.ErrorCode `json:"reason"`
	Execution      struct {
		State    string          `json:"state"`
		RunID    *ports.RunID    `json:"run_id"`
		Verified json.RawMessage `json:"verified"`
		Stop     json.RawMessage `json:"stop_requested"`
	} `json:"execution"`
	Pending []struct {
		Kind       string                    `json:"kind"`
		ID         ports.RequestID           `json:"request_id"`
		Occurrence *ports.DecisionOccurrence `json:"occurrence"`
	} `json:"pending"`
	Product struct {
		ID        ports.ProductID `json:"product_id"`
		RunID     ports.RunID     `json:"run_id"`
		InputSHA  *ports.SHA256   `json:"input_sha256"`
		TaskInput struct {
			SHA *ports.SHA256 `json:"sha256"`
		} `json:"task_input"`
	} `json:"product"`
	Acceptance struct {
		Disposition string            `json:"disposition"`
		State       ports.EffectState `json:"state"`
		Product     ports.ProductID   `json:"product_id"`
		Run         ports.RunID       `json:"run_id"`
	} `json:"acceptance"`
	ActionDetails        standaloneActionDetails   `json:"action_item_details"`
	AcceptanceOccurrence *ports.DecisionOccurrence `json:"acceptance_occurrence"`
}

type standaloneActionDetails struct {
	InputSHA      *ports.SHA256  `json:"input_sha256,omitempty"`
	RecoveryEvent *ports.EventID `json:"recovery_event_id,omitempty"`
	ManualPending *bool          `json:"manual_pending,omitempty"`
}

func (cp standaloneActionCheckpoint) manualPending(spec ports.FrozenSpec) bool {
	if cp.ActionDetails.ManualPending != nil {
		return *cp.ActionDetails.ManualPending
	}
	if cp.Execution.RunID != nil && cp.Acceptance.Run == *cp.Execution.RunID &&
		(cp.Acceptance.Disposition == "accepted" && cp.Acceptance.Product == cp.Product.ID || cp.Acceptance.State == ports.EffectApplied) {
		return false
	}
	return task.NeedsManualAcceptance(cp.Status, cp.Reason) || cp.Status == "completed" && cp.Reason == nil &&
		task.HasManualCriteria(spec)
}

func (s Service) standaloneActionItems(ctx context.Context, view *actionItemView, row ports.ClusterTask) error {
	var cp standaloneActionCheckpoint
	if row.Snapshot != nil && json.Unmarshal(row.Snapshot.Document, &cp) != nil {
		return contract.Error(ports.ErrInvalidEvidence, &row.Task.ID)
	}
	obs := ports.ActionObservation{RunID: cp.Execution.RunID, ObservedAt: row.ObservedAt, RecoveryEvent: cp.ActionDetails.RecoveryEvent}
	if obs.RunID == nil || !contract.ValidID(string(*obs.RunID), "run") {
		obs.RunID, obs.RecoveryEvent = nil, nil
	}
	if obs.RecoveryEvent == nil && row.Snapshot != nil {
		obs.RecoveryEvent = task.ActionRecoveryEvent(row.Snapshot.Document, obs.RunID)
	}
	if row.Desired != "stop" && cp.Status != "completed" {
		for _, q := range cp.Pending {
			if q.Kind == ports.ReviewBudgetQuestion {
				obs.ReviewBudgetID = q.ID
			}
			task.ObserveActionQuestion(&obs, q.ID, q.Occurrence, row.Placement.LocalTaskID, row.Task.ID)
		}
	}
	manual := row.Desired != "stop" && cp.manualPending(row.Spec)
	if manual && obs.RunID != nil && cp.Product.RunID == *obs.RunID {
		obs.ProductID, obs.InputSHA = cp.Product.ID, cp.Product.InputSHA
		if obs.InputSHA == nil {
			obs.InputSHA = cp.ActionDetails.InputSHA
		}
		if obs.InputSHA == nil {
			obs.InputSHA = cp.Product.TaskInput.SHA
		}
		obs.Acceptance = task.PublicActionOccurrence(cp.AcceptanceOccurrence, row.Placement.LocalTaskID, row.Task.ID)
	}
	unknown := task.UnknownActionState(cp.Status, cp.Reason) || cp.Execution.State == "unknown" ||
		row.Status == "dispatch_unknown" || task.UnknownActionState(string(row.Status), row.Fault)
	var effectID string
	if row.Status == "dispatch_unknown" || row.Status == "stop_requested" || row.Status == "reconciling" {
		cmd, err := s.Authority.PendingCommand(ctx, row.Task.ID)
		if err != nil {
			return err
		}
		if cmd != nil && cmd.State == ports.CommandUnknown {
			unknown = true
			if !task.UnknownActionState(cp.Status, cp.Reason) && cp.Execution.State != "unknown" {
				effectID = string(cmd.ID)
			}
		}
	}
	node := row.Placement.Node
	if len(obs.Questions) == 0 && !manual && !unknown {
		switch {
		case row.Status == "completed", row.Status == "stopped":
			return nil
		case row.Status == "blocked" && row.Fault == nil && row.Snapshot != nil:
			return nil
		}
	}
	var gap string
	switch {
	case row.Fault != nil || row.Status == "queued" && row.Snapshot != nil || row.Status == "dispatch_unknown":
		gap = "checkpoint_unconfirmed"
	case manual && !contract.ValidProduct(obs.ProductID):
		gap = "product_binding_unavailable"
	case row.Status == "waiting_input" && cp.Pending == nil:
		gap = "question_refs_unavailable"
	}
	view.targets = append(view.targets, actionItemTarget{row.Task, row.Placement.Repo, node, obs, gap, manual, unknown, effectID})
	return nil
}

func (s Service) parentActionItems(ctx context.Context, c ports.Caller, req ports.ActionItemsRequest, view *actionItemView, id ports.TaskID) error {
	_, p, member, err := s.target(ctx, c, ports.OpActionItems, ports.TaskTarget{TaskID: id}, "")
	if err != nil {
		return err
	}
	if p == nil || member != nil {
		return contract.Error(ports.ErrNotFound, nil)
	}
	if p.Status == "completed" || p.Status == "stopped" || req.Repo != nil && p.Task.Repository.Alias != *req.Repo {
		return nil
	}
	follow, err := parent.ReadFollowThrough(ctx, s.Authority, c, *p)
	if err != nil {
		return err
	}
	if !req.QuestionsOnly {
		for _, f := range follow {
			if f.TaskID == p.Task.ID && req.Node == nil {
				base := task.ActionItemBase(p.Task, p.Task.Repository.Alias, nil, ports.ActionObservation{ObservedAt: f.Since}, "current")
				view.items = task.AppendFollowThroughItem(view.items, base, f)
			}
		}
	}
	spec := record.Get[record.Object](record.Object{"spec": p.Definition.Document}, "spec")
	sites := record.Get[map[ports.NodeID]record.Object](spec, "capabilities")
	for _, ch := range append(slices.Clone(p.Children), p.Final) {
		nodeID, err := site(*p, ch.Task.ChildName, false)
		if err != nil {
			return err
		}
		if req.Node != nil && nodeID != *req.Node {
			continue
		}
		repo, ok := p.Definition.NodeRepositories[nodeID]
		if !ok {
			return contract.Error(ports.ErrBindingChanged, nil)
		}
		if req.Repo != nil && repo.Alias != *req.Repo {
			continue
		}
		if _, err = s.authorize(ctx, c, ports.OpActionItems, nil, &repo.Alias, &nodeID); err != nil {
			if missing(err) {
				continue
			}
			return err
		}
		obs := task.ParentActionObservation(ch)
		if p.Stop {
			obs.Questions = nil
		}
		manual := !p.Stop && task.ParentAwaitingAcceptance(ch)
		unknown := task.UnknownActionState(ch.State, childSummary(ch, *p).Blocker)
		changed := !unknown && task.ParentProductChanged(*p, ch)
		waiting := !p.Stop && ch.State == "waiting_input"
		node := view.nodes[nodeID].Binding
		node.Node = nodeID
		if pinned := record.Get[ports.InstanceID](sites[nodeID], "instance_id"); pinned != "" {
			node.Instance = pinned
		}
		for _, f := range follow {
			if !f.Current || f.TaskID != ch.Task.ID || unknown || manual || changed {
				continue
			}
			// ReadFollowThrough fences the run, generation and epoch. Only
			// acknowledged IDs can supersede a checkpoint's question list.
			if len(f.AnsweredQuestions) != 0 {
				obs.Questions = slices.DeleteFunc(obs.Questions, func(q ports.RequestID) bool {
					return slices.Contains(f.AnsweredQuestions, q)
				})
				if f.Reason == "ANSWER_RECORDED" && len(obs.Questions) == 0 {
					waiting = false
				}
			}
			if !req.QuestionsOnly && len(obs.Questions) == 0 {
				base := task.ActionItemBase(ch.Task, repo.Alias, &node, obs, "current")
				view.items = task.AppendFollowThroughItem(view.items, base, f)
			}
		}
		if !changed && len(obs.Questions) == 0 && !manual && !unknown && !waiting && !task.HoldsChildSlot(ch.State) {
			continue
		}
		if changed {
			// The parent owns this invalidation, independently of node liveness.
			obs.ObservedAt = &p.Updated
			base := task.ActionItemBase(ch.Task, repo.Alias, &node, obs, "current")
			view.items = append(view.items, task.ProductChangedItem(base, *ch.RunID))
			continue
		}
		var gap string
		switch {
		case waiting && len(obs.Questions) == 0:
			gap = "question_refs_unavailable"
		case manual && !contract.ValidProduct(obs.ProductID):
			gap = "product_binding_unavailable"
		}
		view.targets = append(view.targets, actionItemTarget{ch.Task, repo.Alias, node, obs, gap, manual, unknown, ""})
	}
	return nil
}

func (s Service) finishActionItems(ctx context.Context, v *actionItemView) {
	if s.NodesRPC != nil && s.RPCTimeout > 0 {
		var wg sync.WaitGroup
		var mu sync.Mutex
		slots := make(chan struct{}, 8)
		seen := map[ports.NodeBinding]bool{}
		for _, target := range v.targets {
			binding := target.node
			node := v.nodes[binding.Node]
			if seen[binding] || binding.Instance == "" || binding != node.Binding || !node.Current || node.Error != nil {
				continue
			}
			seen[binding] = true
			wg.Go(func() {
				select {
				case slots <- struct{}{}:
					defer func() { <-slots }()
				case <-ctx.Done():
					return
				}
				call, cancel := context.WithTimeout(ctx, min(s.RPCTimeout, 2*time.Second))
				defer cancel()
				probe, err := s.NodesRPC.Health(call, binding)
				mu.Lock()
				v.links[binding] = err == nil && probe.Binding == binding && probe.Current && probe.Ready && probe.Error == nil
				mu.Unlock()
			})
		}
		wg.Wait()
	}
	for _, t := range v.targets {
		gap := v.actionGap(t.node, t.observation.ObservedAt)
		if gap == "" {
			gap = t.gap
		}
		v.add(t.task, t.repo, t.node, t.observation, gap, t.manual, t.unknown, t.unknownID)
	}
}

func (view *actionItemView) actionGap(node ports.NodeBinding, observed *time.Time) string {
	n := view.nodes[node.Node]
	if node.Instance == "" || n.Binding != node {
		return "source_binding_unavailable"
	}
	if !view.links[node] {
		return "source_unavailable"
	}
	if observed == nil {
		return "checkpoint_unavailable"
	}
	if age := view.now.Sub(*observed); age > task.ActionObservationTTL || age < -time.Second {
		return "checkpoint_stale"
	}
	return ""
}

func (v *actionItemView) add(b ports.TaskBinding, repo ports.RepoAlias, node ports.NodeBinding, o ports.ActionObservation, gap string, manual, unknown bool, unknownID string) {
	freshness := "current"
	if gap != "" {
		freshness = "last_known"
		if o.ObservedAt == nil {
			freshness = "unknown"
		}
		v.gaps = append(v.gaps, ports.ActionItemGap{Source: string(node.Node), SourceInstance: node.Instance, TaskID: b.ID, ObservedAt: o.ObservedAt, Code: gap})
	}
	base := task.ActionItemBase(b, repo, &node, o, freshness)
	v.items = task.AppendActionItems(v.items, base, o, manual, unknown, unknownID)
}
