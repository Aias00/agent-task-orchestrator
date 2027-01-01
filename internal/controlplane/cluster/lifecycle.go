package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

type lifecycleNodeRPC interface {
	ReadLifecycle(context.Context, ports.NodeBinding, ports.LifecycleNodeRequest) (ports.LifecycleNodePage, error)
}

type lifecycleCollector interface {
	ClaimLifecycleStream(context.Context) (*ports.LifecycleStream, error)
	FinishLifecycleStream(context.Context, ports.LifecycleStream, *ports.LifecycleNodePage) error
}

type clusterLifecycleReader interface {
	LifecycleParent(context.Context, ports.TaskID, ports.TaskID, *ports.RunID, int64, int) (ports.LifecyclePage, error)
	LifecycleStreams(context.Context, ports.TaskID, int64, int) ([]ports.LifecycleStream, error)
	LifecycleStream(context.Context, ports.TaskID, int64) (ports.LifecycleStream, error)
	LifecycleCommandRun(context.Context, ports.TaskID, ports.CommandID) (ports.RunID, error)
	LifecycleNodeEvents(context.Context, int64, *ports.RunID, int64, int) (ports.LifecyclePage, error)
	LifecycleRunTask(context.Context, ports.RunID) (ports.TaskID, error)
}

func (n *Node) ReadLifecycle(ctx context.Context, binding ports.NodeBinding, req ports.LifecycleNodeRequest) (ports.LifecycleNodePage, error) {
	var out ports.LifecycleNodePage
	if err := n.verifyBinding(binding, false); err != nil {
		return out, err
	}
	if req.Stream.Node != binding || req.Limit < 1 || req.Limit > 100 {
		return out, contract.Error(ports.ErrInvalidEvidence, nil)
	}
	authority, ok := n.Authority.(interface {
		VerifyLifecycleStream(context.Context, ports.LifecycleStream) error
	})
	runtime, hasRuntime := n.Runtime.(interface {
		ReadLifecycle(context.Context, ports.LifecycleStream, int) (ports.LifecycleNodePage, error)
	})
	if !ok {
		return out, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	if err := authority.VerifyLifecycleStream(ctx, req.Stream); err != nil {
		return out, err
	}
	switch req.Stream.Source {
	case "journal":
		if journal, ok := n.Journal.(interface {
			LifecycleCommandEvents(context.Context, ports.LifecycleStream, int) (ports.LifecycleNodePage, error)
		}); ok {
			return journal.LifecycleCommandEvents(ctx, req.Stream, req.Limit)
		}
	case "runtime":
		if hasRuntime {
			return runtime.ReadLifecycle(ctx, req.Stream, req.Limit)
		}
	}
	return out, contract.Error(ports.ErrUnsupportedCapability, nil)
}

func (r LocalNodeRuntime) ReadLifecycle(ctx context.Context, stream ports.LifecycleStream, limit int) (ports.LifecycleNodePage, error) {
	if h, ok := r.Host.(interface {
		ReadLifecycle(context.Context, ports.LifecycleStream, int) (ports.LifecycleNodePage, error)
	}); ok {
		return h.ReadLifecycle(ctx, stream, limit)
	}
	return ports.LifecycleNodePage{}, contract.Error(ports.ErrUnsupportedCapability, nil)
}

func (s *Scheduler) collectLifecycle(ctx context.Context, store lifecycleCollector, nodes lifecycleNodeRPC) {
	call, cancel := context.WithTimeout(ctx, min(s.RPCTimeout, 5*time.Second))
	stream, err := store.ClaimLifecycleStream(call)
	cancel()
	if err != nil || stream == nil {
		return
	}
	call, cancel = context.WithTimeout(ctx, min(s.RPCTimeout, 5*time.Second))
	page, err := nodes.ReadLifecycle(call, stream.Node, ports.LifecycleNodeRequest{Stream: *stream, Limit: 100})
	cancel()
	call, cancel = context.WithTimeout(ctx, min(s.RPCTimeout, 5*time.Second))
	defer cancel()
	if err != nil {
		_ = store.FinishLifecycleStream(call, *stream, nil)
		return
	}
	if err = store.FinishLifecycleStream(call, *stream, &page); errorCode(err) == ports.ErrInvalidEvidence {
		_ = store.FinishLifecycleStream(call, *stream, nil)
	}
}

func (s *Scheduler) runLifecycle(ctx context.Context, interval time.Duration) {
	store, ok := s.Authority.(lifecycleCollector)
	nodes, hasRPC := s.Nodes.(lifecycleNodeRPC)
	if !ok || !hasRPC {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		s.collectLifecycle(ctx, store, nodes)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (r RemoteBackend) trackLifecycleMember(ctx context.Context, fence ports.ParentFence, node ports.NodeBinding) error {
	if a, ok := r.Authority.(interface {
		TrackLifecycleMember(context.Context, ports.ParentFence, ports.NodeBinding) error
	}); ok {
		call, cancel := context.WithTimeout(ctx, min(r.Timeout, 500*time.Millisecond))
		defer cancel()
		return a.TrackLifecycleMember(call, fence, node)
	}
	return nil
}

func (s Service) Lifecycle(ctx context.Context, c ports.Caller, q ports.LifecycleRequest) (ports.LifecycleView, error) {
	target := ports.TaskTarget{TaskID: q.TaskID}
	scope, err := s.authorize(ctx, c, ports.OpTrace, &target, nil, nil)
	if err != nil {
		return ports.LifecycleView{}, err
	}
	if scope.Task == nil || scope.Task.ID != q.TaskID {
		return ports.LifecycleView{}, contract.Error(ports.ErrNotFound, nil)
	}
	store, streams := s.Authority.(clusterLifecycleReader)
	b := *scope.Task
	var p *ports.ParentSnapshot
	var ch *ports.ChildSnapshot
	if b.Kind == ports.ParentTask {
		v, err := s.Authority.Parent(ctx, b.ID)
		if err != nil {
			return ports.LifecycleView{}, err
		}
		p = &v
	} else if b.Kind != ports.StandaloneTask {
		_, p, ch, err = s.target(ctx, c, ports.OpTrace, target, "")
		if err != nil {
			return ports.LifecycleView{}, err
		}
	}
	out := record.LifecycleView(b, p, ch)
	if p == nil {
		row, err := s.Authority.ClusterTask(ctx, b.ID)
		if err != nil {
			return out, err
		}
		out.State = string(row.Status)
		stop := row.Desired == "stop"
		out.Stop = &stop
		out.Epoch = row.Task.ControlEpoch
		if row.Snapshot != nil {
			var snapshot struct {
				Execution struct {
					Run *ports.RunID `json:"run_id"`
				} `json:"execution"`
			}
			if json.Unmarshal(row.Snapshot.Document, &snapshot) == nil {
				out.RunID = snapshot.Execution.Run
			}
		}
	}
	if !streams {
		return s.journalLifecycle(ctx, c, q, out, b, p)
	}
	if p == nil && (q.Source == "" || q.Source == "controller") {
		page, err := store.LifecycleParent(ctx, b.ID, "", q.RunID, q.Cursor, q.Limit)
		if err != nil {
			return out, err
		}
		out.Sources["controller"] = page
		for _, entry := range page.Entries {
			if entry.Kind == "task_admitted" {
				out.Origin, _ = entry.Facts["business_origin"].(string)
				break
			}
		}
	}
	if p != nil && (q.Source == "" || q.Source == "dag") {
		var member ports.TaskID
		if ch != nil {
			member = b.ID
		}
		page, err := store.LifecycleParent(ctx, p.Task.ID, member, q.RunID, q.Cursor, q.Limit)
		if err != nil {
			return out, err
		}
		out.Sources["dag"] = page
	}
	if q.Source == "" || q.Source == "commands" {
		page, err := s.lifecycleCommands(ctx, b, p, q)
		if err != nil {
			return out, err
		}
		out.Sources["commands"] = page
	}
	if streamID, selected := strings.CutPrefix(q.Source, "node:"); selected {
		id, err := strconv.ParseInt(streamID, 10, 64)
		if err != nil || id < 1 {
			return out, contract.Error(ports.ErrUsage, nil)
		}
		stream, err := store.LifecycleStream(ctx, b.ID, id)
		if err != nil {
			return out, err
		}
		out.Remote = []ports.LifecycleStream{stream}
		page, err := store.LifecycleNodeEvents(ctx, id, q.RunID, q.Cursor, q.Limit)
		if err == nil {
			out.Sources[q.Source] = page
		}
		return out, err
	}
	if q.Source == "" || q.Source == "streams" {
		out.Remote, err = store.LifecycleStreams(ctx, b.ID, q.Cursor, q.Limit+1)
		if err != nil {
			return out, err
		}
		if len(out.Remote) > q.Limit {
			next := out.Remote[q.Limit-1].ID
			out.Remote, out.RemoteNext = out.Remote[:q.Limit], &next
		}
		if len(out.Remote) == 0 {
			out.RuntimeEvidence = "not_reported"
		}
	}
	if q.Source == "" && b.Kind != ports.ParentTask && len(out.Remote) <= 4 && out.RemoteNext == nil {
		for _, stream := range out.Remote {
			if stream.Cursor == 0 {
				continue
			}
			page, err := store.LifecycleNodeEvents(ctx, stream.ID, q.RunID, q.Cursor, q.Limit)
			if err != nil {
				return out, err
			}
			out.Sources[fmt.Sprintf("node:%d", stream.ID)] = page
		}
	}
	return out, nil
}

// A host-local controller has a command journal but no replicated stream
// collector. Resolve the target at the authority first, then read the original
// site's evidence through the same fenced RPC as a structured trace.
func (s Service) journalLifecycle(ctx context.Context, c ports.Caller, q ports.LifecycleRequest, view ports.LifecycleView, b ports.TaskBinding, p *ports.ParentSnapshot) (ports.LifecycleView, error) {
	if err := record.ValidateLifecyclePage(q.Cursor, q.Limit); err != nil {
		return view, err
	}
	switch q.Source {
	case "", "controller", "commands", "ingress", "receipts", "dag", "runtime", "streams":
	default:
		return view, contract.Error(ports.ErrNotFound, nil)
	}
	if q.Source == "dag" && p == nil || q.Source == "controller" && p != nil {
		return view, contract.Error(ports.ErrNotFound, nil)
	}
	if p != nil && (q.Source == "" || q.Source == "dag") {
		if history, ok := s.Authority.(interface {
			MigratedDAGHistory(context.Context, ports.TaskID, ports.TaskID, *ports.RunID, int64, int) (ports.LifecyclePage, bool, error)
		}); ok {
			var member ports.TaskID
			if b.Kind != ports.ParentTask {
				member = b.ID
			}
			page, found, err := history.MigratedDAGHistory(ctx, p.Task.ID, member, q.RunID, q.Cursor, q.Limit)
			if err != nil {
				return view, err
			}
			if found {
				view.Sources["dag"] = page
				if q.Source == "dag" {
					return view, nil
				}
			}
		}
	}
	if q.Source == "" || q.Source == "commands" || q.Source == "controller" || q.Source == "dag" {
		page, err := s.lifecycleCommands(ctx, b, p, q)
		if err != nil {
			return view, err
		}
		view.Sources["commands"] = page
	}
	if b.Kind == ports.ParentTask || q.Source != "" && q.Source != "runtime" {
		return view, nil
	}
	cursor := ports.EventID(q.Cursor)
	limit := min(q.Limit, contract.TracePageLimit)
	observed, err := s.Trace(ctx, c, ports.TraceRequest{Target: ports.TaskTarget{TaskID: b.ID}, Cursor: &cursor, Limit: &limit})
	if err != nil {
		if q.Source != "" || !missing(err) && !ports.Is(err, ports.ErrNodeUnavailable) && !ports.Is(err, ports.ErrNodeTimeout) {
			return view, err
		}
		view.RuntimeEvidence = "not_reported"
		return view, nil
	}
	page := ports.LifecyclePage{Entries: []ports.LifecycleEntry{}}
	if observed.NextCursor != nil {
		page.Next = new(int64(*observed.NextCursor))
	}
	for _, event := range observed.Events {
		if q.RunID != nil && !ports.Equal(q.RunID, event.Ref.RunID) {
			continue
		}
		kind, facts := record.LifecycleFacts(event.Kind, string(event.Detail))
		page.Entries = append(page.Entries, ports.LifecycleEntry{TaskID: b.ID, RunID: event.Ref.RunID, At: event.OccurredAt,
			Cursor: int64(event.Ref.ID), EventID: fmt.Sprintf("runtime:%d", event.Ref.ID), Kind: kind, Facts: facts})
	}
	view.Sources["runtime"] = page
	view.RuntimeEvidence = "observed"
	return view, nil
}

func (s Service) lifecycleCommands(ctx context.Context, b ports.TaskBinding, p *ports.ParentSnapshot, q ports.LifecycleRequest) (out ports.LifecyclePage, err error) {
	out.Entries = []ports.LifecycleEntry{}
	page := ports.InputPage{Cursor: &q.Cursor, Limit: &q.Limit}
	if p == nil {
		rows, err := s.Authority.CommandHistory(ctx, b.ID, page)
		if err != nil {
			return out, err
		}
		out.Next = rows.NextCursor
		for _, cmd := range rows.Items {
			var submission struct {
				Data struct {
					Run *ports.RunID `json:"run_id"`
				} `json:"data"`
			}
			if len(cmd.Result) > 0 && json.Unmarshal(cmd.Result, &submission) != nil {
				return out, contract.Error(ports.ErrInvalidEvidence, &b.ID)
			}
			if q.RunID != nil && !ports.Equal(q.RunID, submission.Data.Run) {
				continue
			}
			out.Entries = append(out.Entries, ports.LifecycleEntry{RunID: submission.Data.Run, Cursor: cmd.Sequence, EventID: string(cmd.ID),
				TaskID: b.ID, CommandID: cmd.ID, Kind: string(cmd.Kind), State: string(cmd.State), At: cmd.CreatedAt,
				Facts: map[string]any{"control_version": cmd.Version}})
		}
		return out, nil
	}
	rows, err := s.Authority.ParentCommandHistory(ctx, p.Task.ID, page)
	if err != nil {
		return out, err
	}
	out.Next = rows.NextCursor
	for _, cmd := range rows.Items {
		id := p.Task.ID
		if cmd.Target.ChildName == p.Final.Task.ChildName {
			id = p.Final.Task.ID
		} else if cmd.Target.ChildName != "" {
			for _, c := range p.Children {
				if c.Task.ChildName == cmd.Target.ChildName {
					id = c.Task.ID
					break
				}
			}
		}
		if b.Kind != ports.ParentTask && id != b.ID || q.RunID != nil && !ports.Equal(q.RunID, cmd.Target.RunID) {
			continue
		}
		out.Entries = append(out.Entries, ports.LifecycleEntry{Cursor: cmd.Sequence, EventID: string(cmd.ID),
			TaskID: id, CommandID: cmd.ID, Kind: string(cmd.Kind), State: string(cmd.State), RunID: cmd.Target.RunID,
			Facts: map[string]any{"control_epoch": cmd.Target.ControlEpoch, "generation": cmd.Target.Generation}})
	}
	return out, nil
}

func (s Service) LifecycleTask(ctx context.Context, c ports.Caller, run ports.RunID) (ports.TaskID, error) {
	store, ok := s.Authority.(interface {
		LifecycleRunTask(context.Context, ports.RunID) (ports.TaskID, error)
	})
	if !ok {
		return "", contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	id, err := store.LifecycleRunTask(ctx, run)
	if err != nil {
		return "", err
	}
	if _, err := s.authorize(ctx, c, ports.OpTrace, &ports.TaskTarget{TaskID: id}, nil, nil); err != nil {
		return "", err
	}
	return id, nil
}

// ResolveIngress adds node-reported run identity to a proven command link.
// The ingress outcome and acknowledgement timestamps are left as recorded.
func (s Service) ResolveIngress(ctx context.Context, caller ports.Caller, a ports.IngressAttempt) (ports.IngressAttempt, error) {
	if a.RunID != "" || a.TaskID == "" || a.CommandID == "" {
		return a, nil
	}
	if _, err := s.authorize(ctx, caller, ports.OpTrace, &ports.TaskTarget{TaskID: a.TaskID}, nil, nil); err != nil {
		return a, err
	}
	if store, ok := s.Authority.(interface {
		LifecycleCommandRun(context.Context, ports.TaskID, ports.CommandID) (ports.RunID, error)
	}); ok {
		run, err := store.LifecycleCommandRun(ctx, a.TaskID, a.CommandID)
		if err != nil {
			return a, err
		}
		a.RunID = run
	}
	return a, nil
}
