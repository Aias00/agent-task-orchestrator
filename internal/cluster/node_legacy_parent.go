package cluster

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

type legacyParentReader interface {
	LegacyParentMember(context.Context, ports.NodeBinding, ports.TaskID, string, *ports.ParentFence, string, string) (ports.ParentSnapshot, error)
	LegacyParentCommand(context.Context, ports.NodeBinding, ports.ParentFence, ports.CommandID, ports.CommandKind) error
}

func (n *Node) LegacyParent(ctx context.Context, b ports.NodeBinding, id ports.TaskID, name string, control *ports.ParentFence, op string, payload map[string]any) (result any, err error) {
	if err := n.verifyBinding(b, false); err != nil {
		return nil, err
	}
	if n.Parent == nil {
		return nil, contract.Error(ports.ErrClusterTaskConfigRequired, nil)
	}
	authority, ok := n.Parent.Authority.(legacyParentReader)
	if !ok {
		return nil, contract.Error(ports.ErrClusterTaskConfigRequired, nil)
	}
	isBundle := strings.HasPrefix(op, "workflow_bundle_")
	source, _ := payload["source"].(string)
	takesPayload := isBundle || op == "workflow_sync_input" || op == "workflow_evidence" ||
		op == "workflow_answer" || op == "workflow_recover" || op == "workflow_resolve"
	if !takesPayload && len(payload) != 0 {
		return nil, contract.Error(ports.ErrUsage, &id)
	}
	snap, err := authority.LegacyParentMember(ctx, b, id, name, control, op, source)
	if err != nil {
		return nil, err
	}
	ch, err := childSnapshot(snap, name)
	if err != nil {
		return nil, err
	}
	if control != nil {
		original := *control
		defer func() {
			if err != nil {
				return
			}
			latest := original
			_, err = authority.LegacyParentMember(ctx, b, id, name, &latest, op, source)
			if err == nil && (latest.Generation != original.Generation || !equal(latest.RunID, original.RunID) ||
				!equal(latest.ManifestSHA, original.ManifestSHA)) {
				err = contract.Error(ports.ErrStaleRequest, &id)
			}
			if err != nil {
				result = nil
			}
		}()
	}
	if isBundle {
		ex, err := legacyBundleExecution(snap, name, control)
		if err != nil {
			return nil, err
		}
		return n.legacyBundle(ctx, b, snap, ex, op, payload)
	}
	if control != nil {
		if op == "workflow_stop" {
			if err := n.StopChild(ctx, b, *control); err != nil {
				return nil, err
			}
			return map[string]any{"stopped": true}, nil
		}
		switch op {
		case "workflow_integrate":
			manifest, err := n.legacyIntegrate(ctx, b, *control)
			if record.Is(err, ports.ErrDecisionConflict) {
				return map[string]any{"manifest": manifest.Document, "conflict": true}, nil
			}
			if err != nil {
				return nil, err
			}
			return map[string]any{"manifest": manifest.Document, "conflict": false}, nil
		case "workflow_answer", "workflow_recover", "workflow_resolve":
			command, ok := payload["command_id"].(string)
			if len(payload) != 1 || !ok || !contract.ValidID(command, "command") {
				return nil, contract.Error(ports.ErrUsage, &id)
			}
			key := ports.CommandID(command)
			kind := ports.CommandKind(strings.TrimPrefix(op, "workflow_"))
			if err := authority.LegacyParentCommand(ctx, b, *control, key, kind); err != nil {
				return nil, err
			}
			switch kind {
			case ports.CommandResolve:
				manifest, err := n.ResolveChild(ctx, b, *control, key)
				fields := record.Get[record.Object](record.Object{"manifest": manifest.Document}, "manifest")
				return fields["resolution"], err
			case ports.CommandAnswer:
				receipt, err := n.AnswerChild(ctx, b, *control, key)
				return receipt.Detail, err
			default:
				receipt, err := n.RecoverChild(ctx, b, *control, key)
				return receipt.Detail, err
			}
		case "workflow_artifact":
			product, err := n.ExportChild(ctx, b, *control)
			if err != nil {
				return nil, err
			}
			if product.Bundle == nil {
				return nil, invalidBundle()
			}
			row, err := n.Parent.Backend.Store.Task(ctx, product.TaskID)
			if err != nil {
				return nil, err
			}
			if row.Product == nil || row.Product.ID != product.ProductID || row.Product.Run.RunID != product.RunID {
				return nil, contract.Error(ports.ErrProductChanged, &id)
			}
			out := map[string]any{"task_id": product.TaskID, "run_id": product.RunID, "product_id": product.ProductID,
				"commit": product.Commit, "tree": product.Tree, "bundle": parent.BundleDocument(*product.Bundle)}
			if row.Product.InputRevision != nil && *row.Product.InputRevision > 0 && row.Product.InputSHA256 != nil {
				out["input_revision"], out["input_material_sha256"] = *row.Product.InputRevision, *row.Product.InputSHA256
			}
			return out, nil
		case "workflow_sync_input":
			run, runOK := payload["run_id"].(string)
			generation, genOK := payload["generation"].(json.Number)
			if len(payload) != 2 || !runOK || !contract.ValidID(run, "run") || !genOK {
				return nil, contract.Error(ports.ErrUsage, &id)
			}
			gen, err := generation.Int64()
			if err != nil || ports.Generation(gen) != ch.Generation || ch.RunID == nil ||
				string(*ch.RunID) != run || (ch.State != "running" && ch.State != "launching") {
				return nil, contract.Error(ports.ErrStaleRequest, &id)
			}
			err = n.SyncChildInput(ctx, b, *control)
			return map[string]any{"stored": true}, err
		case "workflow_submit", "workflow_resume":
		default:
			return nil, contract.Error(ports.ErrUsage, &id)
		}
		if ch.Manifest == nil || ch.Manifest.InputTree == nil {
			return nil, contract.Error(ports.ErrInvalidEvidence, &id)
		}
		if err := n.checkLegacyLaunchBundles(ctx, snap, name, *control); err != nil {
			return nil, err
		}
		var run ports.RunID
		if op == "workflow_submit" {
			if ch.RunID != nil {
				return nil, contract.Error(ports.ErrStaleRequest, &id)
			}
			run, err = n.SubmitChild(ctx, b, *control)
		} else {
			fields := record.Get[record.Object](record.Object{"child": ch.Document}, "child")
			prior := record.Get[ports.RunID](fields, "resume_from")
			if ch.RunID == nil || *ch.RunID != prior {
				return nil, contract.Error(ports.ErrStaleRequest, &id)
			}
			run, err = n.ResumeChild(ctx, b, *control)
		}
		if err != nil {
			return nil, err
		}
		return map[string]any{"run_id": run}, nil
	}
	lock, err := n.Journal.LockTask(ctx, ch.Task.ID)
	if err != nil {
		return nil, err
	}
	defer lock.Release()
	snap, err = authority.LegacyParentMember(ctx, b, id, name, nil, op, source)
	if err != nil {
		return nil, err
	}
	member, err := childSnapshot(snap, name)
	if err != nil {
		return nil, err
	}
	if member.Task.ID != ch.Task.ID {
		return nil, contract.Error(ports.ErrBindingChanged, &id)
	}
	fence := ports.ParentFence{ParentID: id, ChildName: name, ControlEpoch: snap.Epoch, Generation: member.Generation, RunID: member.RunID}
	if member.Manifest != nil {
		fence.ManifestSHA = &member.Manifest.Digest
	}
	ex, err := n.childExecution(snap, fence, false)
	if err != nil {
		return nil, err
	}
	if op == "workflow_evidence" {
		return n.legacyMemberEvidence(ctx, ex, payload)
	}
	if ex.Manifest.Base == "" {
		return map[string]any{"state": "absent"}, nil
	}
	report, err := n.Parent.Backend.QueryChild(ctx, ex)
	if err != nil {
		return nil, err
	}
	after, err := authority.LegacyParentMember(ctx, b, id, name, nil, op, source)
	if err != nil {
		return nil, err
	}
	if after.Epoch != snap.Epoch || !after.Updated.Equal(snap.Updated) {
		return nil, contract.Error(ports.ErrStaleRequest, &id)
	}
	out := record.Get[record.Object](record.Object{"report": report.Document}, "report")
	if report.Run == nil && (member.RunID != nil || member.State == "launching" || member.State == "resuming") {
		retained, err := n.Journal.LastRun(ctx, member.Task.ID)
		if err != nil {
			return nil, err
		}
		if retained != nil || member.RunID != nil {
			return map[string]any{"state": "unknown", "error": ports.ErrExecutionUnknown}, nil
		}
	}
	if report.Run != nil {
		run := report.Run
		if report.State == "unknown" && run.Reason == nil {
			_ = out.Set("error", ports.ErrExecutionUnknown)
		}
		_ = out.Set("run_outcome", run.Outcome)
		_ = out.Set("run_error", run.Reason)
		_ = out.Set("input_revision", report.Inputs.Covered)
		if report.Product != nil && report.Product.InputSHA256 != nil {
			_ = out.Set("input_material_sha256", report.Product.InputSHA256)
		}
		_ = out.Set("execution_policy", ports.ObserverOnly)
		_ = out.Set("execution_deadline", nil)
		_ = out.Set("observed_at", record.Now())
		if n.Parent.Runtime != nil && record.Equal(member.RunID, &run.Binding.RunID) {
			status := ports.StatusRequest{Target: ports.TaskTarget{TaskID: member.Task.ID}, IncludeRecovery: true}
			view, readErr := n.Parent.Runtime.ReadMemberEvidence(ctx, ex, ports.NodeEvidenceRequest{TaskID: member.Task.ID, Operation: ports.OpStatus, Status: &status})
			if readErr != nil {
				return nil, readErr
			}
			if view.Status == nil || view.Status.Run == nil || view.Status.Run.Binding.RunID != run.Binding.RunID ||
				view.Status.Task.Task.ID != member.Task.ID || !record.Equal(view.Status.Run.Binding.Task.Generation, &member.Generation) {
				return nil, contract.Error(ports.ErrBindingChanged, &id)
			}
			projected := presentation.New().Status(*view.Status)
			_ = out.Set("task_status", projected["status"])
			for _, key := range []string{"input", "runtime_evidence", "watchdog", "stage", "reviewer_configured", "authentication_evidence", "criterion_evidence", "review"} {
				if value, ok := projected[key]; ok {
					_ = out.Set(key, value)
				}
			}
			if execution, ok := projected["execution"].(map[string]any); ok {
				_ = out.Set("elapsed_seconds", execution["elapsed_seconds"])
			}
			if report.State == "waiting_input" || report.State == "stopped" {
				var pending []struct {
					ID ports.RequestID `json:"request_id"`
				}
				bits, _ := json.Marshal(projected["pending"])
				if json.Unmarshal(bits, &pending) == nil && pending != nil {
					_ = out.Set("pending", pending)
				}
			}
			if raw := out["input"]; len(raw) != 0 {
				fields := record.Get[record.Object](out, "input")
				selected := record.Get[record.Object](fields, "snapshot")
				if report.Inputs.Covered == nil {
					_ = out.Set("input_revision", record.Get[*ports.Revision](selected, "revision"))
				}
				if report.Product == nil {
					_ = out.Set("input_material_sha256", record.Get[*ports.SHA256](selected, "sha256"))
				}
			}
		}
	}
	if report.Product != nil {
		_ = out.Set("product_id", report.Product.ID)
	}
	delete(out, "dispatch_not_issued")
	delete(out, "open_questions")
	return out, nil
}

func (n *Node) legacyIntegrate(ctx context.Context, b ports.NodeBinding, f ports.ParentFence) (out ports.IntegrationManifest, err error) {
	lock, err := n.childLock(ctx, b, f)
	if err != nil {
		return out, err
	}
	defer lock.Release()
	err = n.withChild(ctx, f, true, false, true, func(c context.Context, p ports.ParentSnapshot, ex ports.ChildExecution) error {
		if ex.Child.State != "reserved" && ex.Child.State != "preparing" {
			return contract.Error(ports.ErrStaleRequest, &f.ParentID)
		}
		for _, dep := range ex.Manifest.Dependencies {
			bundle, source, err := expectedBundle(p, ex, dep.ChildName)
			if err != nil {
				return err
			}
			status, err := n.Parent.Bundles.CheckBundle(c, ex.Frozen.Repo, *bundle, source == b.Node)
			if err != nil {
				return err
			}
			if !status.Published {
				return invalidBundle()
			}
		}
		var err error
		out, err = n.Parent.Integration.Integrate(c, ex)
		if err != nil || ex.Child.Task.Kind != ports.FinalTask {
			return err
		}
		out, err = parent.EncodeManifest(out, nil)
		if err != nil {
			return err
		}
		if out.InputTree == nil {
			return invalidBundle()
		}
		bundle, err := n.Parent.Bundles.ExportBundle(withBundleScope(c, p), ex.Frozen.Repo, ports.BundleManifest{
			Binding: ports.BundleBinding{ParentID: p.Task.ID, ChildName: parent.Final,
				TaskID: ex.Child.Task.ID, Generation: ex.Child.Generation, InputSHA: out.Digest},
			Base: p.Definition.Spec.Base, Commit: out.Base, Tree: *out.InputTree,
		})
		if err != nil {
			return err
		}
		out, err = parent.EncodeManifest(out, &bundle)
		return err
	})
	return
}

func (n *Node) checkLegacyLaunchBundles(ctx context.Context, p ports.ParentSnapshot, name string, f ports.ParentFence) error {
	ex, err := legacyBundleExecution(p, name, &f)
	if err != nil {
		return err
	}
	for _, dep := range ex.Manifest.Dependencies {
		if _, _, err := expectedBundle(p, ex, dep.ChildName); err != nil {
			return err
		}
	}
	if name != parent.Final {
		return nil
	}
	bundle, source, err := expectedBundle(p, ex, IntegrationSource)
	if err != nil {
		return err
	}
	repo := p.Definition.NodeRepositories[n.Binding.Node]
	status, err := n.Parent.Bundles.CheckBundle(ctx, repo, *bundle, source == n.Binding.Node)
	if err != nil {
		return err
	}
	if !status.Published {
		return invalidBundle()
	}
	return nil
}
