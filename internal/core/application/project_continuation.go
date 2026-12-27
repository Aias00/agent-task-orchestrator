package application

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

type continuationAuthority interface {
	ContinuationEvidence(context.Context, ports.Caller, ports.Continuation, ports.RepoAlias) (ports.ContinuationEvidence, error)
}

func (a *Projects) continuationEvidence(ctx context.Context, c ports.Caller, issue ports.IssueID, repo ports.RepoAlias, source ports.Continuation) (ports.ContinuationEvidence, error) {
	if err := a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		visible, err := a.AuthorizeIssueIn(tx, c, issue, ports.IssueWrite)
		if err != nil {
			return err
		}
		if err := checkProjectRepo(tx, visible.Issue.Project, repo); err != nil {
			return err
		}
		return a.requirePrimaryTeamLink(tx, issue, source.Target.TaskID)
	}); err != nil {
		return ports.ContinuationEvidence{}, err
	}
	authority, ok := a.TeamTasks.(continuationAuthority)
	if !ok {
		return ports.ContinuationEvidence{}, api(ports.ErrUnsupportedCapability)
	}
	return authority.ContinuationEvidence(ctx, c, source, repo)
}

func continuationSpec(spec ports.JSONDocument, evidence ports.ContinuationEvidence, parent bool) (ports.JSONDocument, error) {
	var doc map[string]any
	decoder := json.NewDecoder(bytes.NewReader(spec))
	decoder.UseNumber()
	if err := decoder.Decode(&doc); err != nil {
		return nil, api(ports.ErrInvalidSpec)
	}
	doc["base_ref"] = string(evidence.Commit)
	changes := fmt.Sprintf("\n\nContinuation from product %s at %s (run %s).\n%s",
		evidence.Product, evidence.Commit, evidence.Run, evidence.Material)
	workers := []map[string]any{doc}
	if parent {
		children, ok := doc["children"].([]any)
		if !ok {
			return nil, api(ports.ErrInvalidSpec)
		}
		for _, item := range children {
			child, ok := item.(map[string]any)
			if !ok {
				return nil, api(ports.ErrInvalidSpec)
			}
			workers = append(workers, child)
		}
	}
	for _, target := range workers {
		worker, ok := target["worker_contract"].(map[string]any)
		if !ok {
			return nil, api(ports.ErrInvalidSpec)
		}
		scope, ok := worker["scope"].(string)
		if !ok {
			return nil, api(ports.ErrInvalidSpec)
		}
		worker["scope"] = scope + changes
	}
	return contract.Encode(doc)
}

func (a NativeTeamTasks) ContinuationEvidence(ctx context.Context, c ports.Caller, source ports.Continuation, repo ports.RepoAlias) (out ports.ContinuationEvidence, err error) {
	ctx, err = a.taskContext(ctx, c)
	if err != nil {
		return out, err
	}
	target := ports.TaskTarget(source.Target)
	binding, err := a.AuthorizeTask(ctx, c, target, ports.OpEvidence)
	if err != nil {
		return out, err
	}
	if err := a.CheckProjectTaskRepo(ctx, c, binding, ports.OpEvidence, repo); err != nil {
		return out, err
	}
	out.Continuation = source
	switch binding.Kind {
	case ports.StandaloneTask:
		if a.Queries == nil {
			return out, api(ports.ErrUnsupportedCapability)
		}
		view, err := a.Queries.Status(ctx, c, ports.StatusRequest{Target: target, Surface: true})
		if err != nil {
			return out, err
		}
		fields := record.Get[record.Object](record.Object{"doc": view.Document}, "doc")
		if record.Get[bool](fields, "stop_requested") || view.Run != nil && view.Run.Stop {
			return out, api(ports.ErrStopped)
		}
		if view.Run == nil || view.Run.State != ports.RunSettled || view.Execution.Explanation.State == "unknown" {
			return out, api(ports.ErrExecutionUnknown)
		}
		p := record.Get[record.Object](fields, "product")
		if view.Task.State != "completed" || source.Generation != 0 || view.Run.Binding.RunID != source.Run ||
			record.Get[ports.RunID](p, "run_id") != source.Run || record.Get[ports.ProductID](p, "product_id") != source.Product {
			return out, api(ports.ErrStaleRequest)
		}
		if task.StandaloneProductGate(view, source.Run, source.Product) != "passed" {
			return out, api(ports.ErrChecksRequired)
		}
		out.Commit = record.Get[ports.GitOID](p, "commit")
		input := record.Get[record.Object](p, "task_input")
		out.InputRevision = record.Get[*ports.Revision](input, "revision")
		out.InputSHA = record.Get[ports.SHA256](input, "sha256")
	default:
		if a.Parents == nil {
			return out, api(ports.ErrUnsupportedCapability)
		}
		p, err := a.Parents.Parent(ctx, target.TaskID)
		if err != nil {
			return out, err
		}
		if p.Stop {
			return out, api(ports.ErrStopped)
		}
		if target.ChildTaskID == nil {
			return out, api(ports.ErrUsage)
		}
		members := append(slices.Clone(p.Children), p.Final)
		index := slices.IndexFunc(members, func(m ports.ChildSnapshot) bool { return m.Task.ID == *target.ChildTaskID })
		if index < 0 {
			return out, api(ports.ErrNotFound)
		}
		m := members[index]
		if m.State == "unknown" || m.State == "launching" || m.State == "resuming" || m.State == "running" {
			return out, api(ports.ErrExecutionUnknown)
		}
		if product := m.Artifact; m.State == "passed" && product != nil && product.Generation == source.Generation &&
			product.RunID == source.Run && product.ProductID == source.Product && m.Manifest != nil {
			out.Commit, out.InputSHA = product.Commit, m.Manifest.Digest
			out.InputRevision = m.Input.Covered
			break
		}
		fields := record.Get[record.Object](record.Object{"child": m.Document}, "child")
		for _, historical := range record.Get[[]record.Object](fields, "history") {
			artifact := record.Get[record.Object](historical, "artifact")
			if record.Get[string](historical, "state") != "passed" ||
				record.Get[ports.TaskID](artifact, "task_id") != m.Task.ID ||
				record.Get[ports.Generation](historical, "generation") != source.Generation ||
				record.Get[ports.RunID](historical, "run_id") != source.Run ||
				record.Get[ports.RunID](artifact, "run_id") != source.Run ||
				record.Get[ports.Generation](artifact, "generation") != source.Generation ||
				record.Get[ports.ProductID](artifact, "product_id") != source.Product {
				continue
			}
			manifest, err := parent.ReadManifest(historical["manifest"])
			if err != nil {
				return out, err
			}
			out.Commit, out.InputSHA = record.Get[ports.GitOID](artifact, "commit"), manifest.Digest
			out.InputRevision = record.Get[*ports.Revision](historical, "input_revision")
			break
		}
	}
	if !contract.ValidOID(out.Commit) {
		return out, api(ports.ErrStaleRequest)
	}
	return out, nil
}
