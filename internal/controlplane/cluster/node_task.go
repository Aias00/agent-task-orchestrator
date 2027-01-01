package cluster

import (
	"context"
	"encoding/json"
	"sync"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

type NodeAuthority interface {
	ClusterTask(context.Context, ports.TaskID) (ports.ClusterTask, error)
	ClusterInputs(context.Context, ports.TaskID) ([]ports.InputRecord, error)
	PendingCommand(context.Context, ports.TaskID) (*ports.CommandRecord, error)
	CommandHistory(context.Context, ports.TaskID, ports.InputPage) (ports.Page[ports.CommandRecord], error)
	FenceTask(context.Context, ports.TaskLease, *ports.NodeBinding) (ports.ClusterTask, error)
	SettleCommand(context.Context, ports.ClusterSettlement) error
	NodeInputAuthority
	WithTaskCommandFence(context.Context, ports.LeaseCommand, func(context.Context, ports.ClusterTask, ports.CommandRecord) error) error
}

// NodeInputAuthority locks the same task row used by append and STOP while
// exposing the exact authoritative prefix to a local admission or grant.
// Callbacks perform short host-local effects without calling back into PG or
// waiting for a provider, RPC, or executor acknowledgement.
type NodeInputAuthority interface {
	WithTaskCommandInputs(context.Context, ports.LeaseCommand, func(context.Context, ports.ClusterTask, ports.CommandRecord, []ports.InputRecord) error) error
	WithStandaloneInputs(context.Context, ports.TaskLease, ports.NodeBinding, func(context.Context, ports.ClusterTask, []ports.InputRecord) error) error
}

// StandaloneAdmission separates checkout preparation from the final input
// and process admission. Either stage can lose its grant between transactions.
type StandaloneAdmission struct {
	Prepare func(context.Context, func(context.Context) error) error
	Launch  func(context.Context, ports.RunID, func(context.Context) error) error
}

type StandaloneRuntime interface {
	// Inspect returns the stored public observation with execution, run, idle,
	// STOP, inputs and policy fields in Document and typed fields.
	InspectStandalone(context.Context, ports.ClusterTask) (ports.StatusView, error)
	// ApplyStandalone uses the frozen task and authoritative command. Fresh
	// launches must fence both local materialization and process issuance.
	ApplyStandalone(context.Context, ports.ClusterTask, ports.CommandRecord, *StandaloneAdmission) (ports.JSONDocument, error)
	// ReconcileStandalone is observation/settlement of the original effect.
	// Only authoritative local records can return a known result or no issue.
	ReconcileStandalone(context.Context, ports.ClusterTask, ports.JournalEntry) (ports.EffectState, *ports.RunID, ports.JSONDocument, error)
	SyncStandalone(context.Context, ports.ClusterTask, []ports.InputRecord, ports.TaskLease) error
	FinalizeStandalone(context.Context, ports.ClusterTask, ports.TaskLease) error
	EvidenceStandalone(context.Context, ports.ClusterTask, ports.NodeEvidenceRequest) (ports.NodeEvidence, error)
}

type Node struct {
	WorkspaceDir string // Set only for the host-owned, in-process site.
	AutoFetch    AutoFetchPolicy
	baseFetchMu  sync.Mutex
	baseFetches  map[ports.RepoAlias]ports.BaseFetchObservation
	fetchLocks   sync.Map // Repository key to a single fetch slot.

	Binding           ports.NodeBinding
	Authority         NodeAuthority
	Journal           ports.NodeJournal
	Runtime           StandaloneRuntime
	Codec             ports.ContractCodec
	ManagedRoot       string
	provisionMu       sync.Mutex
	Repositories      map[ports.RepoAlias]ports.Repository
	Observation       func(context.Context) (ports.NodeObservation, error)
	BoardObservations func(context.Context, ports.TaskID) ([]ports.BoardObservation, error)
	boardAfter        ports.TaskID
	boardMu           sync.Mutex
	ValidatePlacement func(context.Context, ports.FrozenSpec, bool) error
	ReconcileExecutor func(context.Context, ports.ClusterTask) error
	Parent            *ParentNode
	HostChecks        *NodeHostChecks
	WorkerVersions    nodeWorkerVersions
	workerRefreshMu   sync.Mutex
	workerRefresh     *workerRefresh
}

var _ ports.NodeRPC = (*Node)(nil)

func (n *Node) verifyBinding(request ports.NodeBinding, initial bool) error {
	if n.Binding.Instance == "" || request.Cluster != n.Binding.Cluster || request.Node != n.Binding.Node ||
		request.Instance != n.Binding.Instance && (!initial || request.Instance != "") {
		return contract.Error(ports.ErrNodeIdentityMismatch, nil)
	}
	return nil
}

func (n *Node) Health(ctx context.Context, binding ports.NodeBinding) (ports.NodeObservation, error) {
	if err := n.verifyBinding(binding, true); err != nil {
		return ports.NodeObservation{}, err
	}
	view, err := n.Observation(ctx)
	if err == nil && view.Binding != n.Binding {
		err = contract.Error(ports.ErrNodeIdentityMismatch, nil)
	}
	return view, err
}

func (n *Node) Validate(ctx context.Context, binding ports.NodeBinding, source ports.SpecSource) (ports.NodeValidation, error) {
	var out ports.NodeValidation
	if err := n.verifyBinding(binding, true); err != nil {
		return out, err
	}
	repo, err := n.repository(ctx, source)
	if err != nil {
		return out, err
	}
	request := ports.SpecNormalization{Source: source, Repository: repo}
	p, err := normalizeWithFetch(ctx, n, request, n.Codec.NormalizeTask)
	if err != nil {
		return out, err
	}
	if p.CheckFiles != nil {
		return out, contract.ErrorDetail(ports.ErrUnsupportedCapability, nil, "check_files requires local execution without delegated checks.")
	}
	if n.ValidatePlacement != nil {
		if err = n.ValidatePlacement(ctx, p, false); err != nil {
			return out, err
		}
	}
	out.Spec = p
	out.Preview, err = contract.ValidationPreview(p, request)
	return out, err
}

func (n *Node) repository(ctx context.Context, source ports.SpecSource) (ports.Repository, error) {
	if source.LocalRepoPath != "" || source.SpecDirectory != "" || source.Node != nil && *source.Node != n.Binding.Node {
		return ports.Repository{}, contract.Error(ports.ErrInvalidRepo, nil)
	}
	repo, err := n.lookupRepository(ctx, source.RepoAlias)
	if err != nil || repo.Root == "" || repo.Key == "" {
		return ports.Repository{}, contract.Error(ports.ErrInvalidRepo, nil)
	}
	return repo, nil
}

func (n *Node) ValidateParent(ctx context.Context, binding ports.NodeBinding, source ports.SpecSource) (ports.NodeParentValidation, error) {
	var out ports.NodeParentValidation
	if err := n.verifyBinding(binding, true); err != nil {
		return out, err
	}
	repo, err := n.repository(ctx, source)
	if err != nil {
		return out, err
	}
	source.Node = &n.Binding.Node
	out.Definition, err = normalizeWithFetch(ctx, n, ports.SpecNormalization{Source: source, Repository: repo}, n.Codec.NormalizeParent)
	if err != nil {
		return out, err
	}
	if n.ValidatePlacement != nil {
		for _, child := range out.Definition.Children {
			if child.Execution != nil && *child.Execution == n.Binding.Node {
				if err = n.ValidatePlacement(ctx, child.Spec, false); err != nil {
					return out, err
				}
			}
		}
		if out.Definition.FinalExecution != nil && *out.Definition.FinalExecution == n.Binding.Node {
			if err = n.ValidatePlacement(ctx, out.Definition.Spec, true); err != nil {
				return out, err
			}
		}
	}
	view, err := n.Health(ctx, binding)
	if err != nil {
		return out, err
	}
	if !view.Ready || view.Runtime == nil || view.Runtime.Declaration.Policy != ports.ObserverOnly {
		return out, contract.Error(ports.ErrRuntimeHandoverIncompatible, nil)
	}
	out.Repository, out.Capabilities, out.Runtime = repo, view.Capabilities.WithoutWorkerDiagnostics(), *view.Runtime
	return out, nil
}

func (n *Node) checkPlacement(ctx context.Context, t ports.ClusterTask) error {
	if t.Spec.CheckFiles != nil && n.WorkspaceDir == "" {
		return contract.Error(ports.ErrUnsupportedCapability, &t.Task.ID)
	}
	repo, err := n.lookupRepository(ctx, t.Placement.Repo)
	if err != nil || t.Placement.Node != n.Binding || t.Spec.Repo != repo || t.Placement.LocalTaskID == "" {
		return contract.Error(ports.ErrBindingChanged, &t.Task.ID)
	}
	return nil
}

func (n *Node) Apply(ctx context.Context, binding ports.NodeBinding, request ports.LeaseCommand) (ports.CommandRecord, error) {
	var command ports.CommandRecord
	if err := n.verifyBinding(binding, false); err != nil {
		return command, err
	}
	if request.Node != binding {
		return command, contract.Error(ports.ErrNodeIdentityMismatch, nil)
	}
	if n.Authority == nil {
		return command, contract.Error(ports.ErrClusterTaskConfigRequired, nil)
	}
	lock, err := n.Journal.LockTask(ctx, request.Lease.TaskID)
	if err != nil {
		return command, err
	}
	defer lock.Release()
	return n.applyLocked(ctx, binding, request)
}

// applyLocked can also finish an interrupted successor admission. Its fixed
// run identity and a durable launch CAS make this retry distinguishable from
// a new dispatch. All other commands retain the normal reconcile-only path.
func (n *Node) applyLocked(ctx context.Context, binding ports.NodeBinding, request ports.LeaseCommand) (ports.CommandRecord, error) {
	var task ports.ClusterTask
	var command ports.CommandRecord
	var entry *ports.JournalEntry
	err := n.Authority.WithTaskCommandFence(ctx, request, func(c context.Context, t ports.ClusterTask, cmd ports.CommandRecord) error {
		if err := n.checkPlacement(ctx, t); err != nil {
			return err
		}
		if cmd.State == ports.CommandUnknown && t.Desired == "stop" && cmd.Version < t.Version && (cmd.Kind.LaunchesStandalone() || cmd.Kind == ports.CommandStop || cmd.Kind == ports.CommandRecover) {
			return contract.Error(ports.ErrStaleRequest, &t.Task.ID)
		}
		task, command = t, cmd
		digest, err := contract.ClusterCommandDigest(cmd.TaskID, string(cmd.Kind), cmd.Version, cmd.Payload)
		if err != nil || digest != cmd.Digest {
			return contract.Error(ports.ErrInvalidEvidence, &t.Task.ID)
		}
		fence := ports.NodeFence{Binding: binding, TaskID: t.Task.ID, Epoch: request.Lease.Epoch, Version: cmd.Version}
		entry, err = n.Journal.ReadCommand(c, fence, cmd)
		if err != nil || entry != nil {
			return err
		}
		if command.State == ports.CommandAcknowledged || command.State == ports.CommandFailed {
			return contract.Error(ports.ErrRequestUnresolved, &t.Task.ID)
		}
		if cmd.Kind.StandaloneMaintenance() && (cmd.State != ports.CommandUnknown || t.Version != cmd.Version) {
			return contract.Error(ports.ErrStaleRequest, &t.Task.ID)
		}
		return nil
	})
	if err != nil {
		return command, err
	}
	if command.Kind.StandaloneMaintenance() && (command.State == ports.CommandAcknowledged || command.State == ports.CommandFailed) {
		if entry.State != ports.EffectApplied {
			return command, contract.Error(ports.ErrRequestUnresolved, &task.Task.ID)
		}
		retained, retainedErr := contract.CanonicalJSON(entry.Receipt)
		settled, settledErr := contract.CanonicalJSON(command.Result)
		if retainedErr != nil || settledErr != nil || string(retained) != string(settled) {
			return command, contract.Error(ports.ErrInvalidEvidence, &task.Task.ID)
		}
		command.Result = entry.Receipt
		return command, nil
	}
	replaying := entry != nil
	if replaying {
		rt, ok := n.Runtime.(LocalNodeRuntime)
		if !ok {
			return n.settleRetained(ctx, request.Lease, task, *entry)
		}
		retry, e := rt.retrySuccessor(ctx, task, *entry)
		if e != nil {
			return command, e
		}
		if !retry {
			return n.settleRetained(ctx, request.Lease, task, *entry)
		}
	}
	if command.Kind.LaunchesStandalone() && task.Desired != "stop" {
		if err := n.refreshBeforeDispatch(ctx); err != nil {
			return command, err
		}
	}
	status, err := n.Runtime.InspectStandalone(ctx, task)
	if err != nil {
		return command, err
	}
	var prior *ports.RunID
	if status.Run != nil {
		prior = &status.Run.Binding.RunID
	}
	validate := func(c context.Context, current ports.ClusterTask, cmd ports.CommandRecord) error {
		if err := n.checkPlacement(c, current); err != nil {
			return err
		}
		if current.Placement != task.Placement || current.Spec.Digest != task.Spec.Digest ||
			current.Spec.Base != task.Spec.Base || cmd.Digest != command.Digest {
			return contract.Error(ports.ErrBindingChanged, &task.Task.ID)
		}
		if cmd.State == ports.CommandAcknowledged || cmd.State == ports.CommandFailed {
			return contract.Error(ports.ErrRequestUnresolved, &task.Task.ID)
		}
		if cmd.Kind.StandaloneMaintenance() && (cmd.State != ports.CommandUnknown || current.Version != cmd.Version) ||
			current.Desired == "stop" && cmd.Version < current.Version && (cmd.Kind.LaunchesStandalone() || cmd.Kind == ports.CommandRecover || cmd.Kind == ports.CommandStop) {
			return contract.Error(ports.ErrStaleRequest, &task.Task.ID)
		}
		return nil
	}
	// Journal reads and reconciliation above can outlive the owner's grant.
	// New reservations and checkout creation each require a live grant.
	prepare := request
	prepare.Prepare = true
	if !replaying {
		err = n.Authority.WithTaskCommandFence(ctx, prepare, func(c context.Context, current ports.ClusterTask, cmd ports.CommandRecord) error {
			if err := validate(c, current, cmd); err != nil {
				return err
			}
			fence := ports.NodeFence{Binding: binding, TaskID: current.Task.ID, Epoch: request.Lease.Epoch, Version: cmd.Version}
			j, err := n.Journal.ReserveCommand(c, ports.JournalEntry{Command: cmd, Fence: fence, LocalTaskID: current.Placement.LocalTaskID, PreviousRunID: prior})
			if err == nil {
				entry = &j
				task, command = current, cmd
			}
			return err
		})
		if err != nil {
			if entry == nil && record.RequiresDecisionGrant(command.Kind) && record.Is(err, ports.ErrForbidden) {
				// No journal reservation exists and the node still holds its
				// task lock. Persist the denial without leaving a dispatch unknown.
				command.State = ports.CommandFailed
				command.Result, err = record.DeniedCommandResult()
				if err != nil {
					return command, err
				}
				return command, n.Authority.SettleCommand(ctx, ports.ClusterSettlement{Lease: request.Lease, Command: &command, Snapshot: &status})
			}
			return command, err
		}
		if entry == nil {
			return command, contract.Error(ports.ErrRequestUnresolved, &request.Lease.TaskID)
		}
	}
	var admission StandaloneAdmission
	refused := false
	admission.Prepare = func(c context.Context, effect func(context.Context) error) error {
		entered := false
		err := n.Authority.WithTaskCommandFence(c, prepare, func(fenced context.Context, current ports.ClusterTask, cmd ports.CommandRecord) error {
			if err := validate(fenced, current, cmd); err != nil {
				return err
			}
			entered = true
			return effect(fenced)
		})
		refused = !entered && record.Is(err, ports.ErrForbidden)
		return err
	}
	admission.Launch = func(c context.Context, run ports.RunID, issue func(context.Context) error) error {
		if run == "" || issue == nil || entry.RunID != nil && (!replaying || *entry.RunID != run) {
			return contract.Error(ports.ErrRequestUnresolved, &task.Task.ID)
		}
		entered := false
		err := n.Authority.WithTaskCommandInputs(c, request, func(fenced context.Context, current ports.ClusterTask, cmd ports.CommandRecord, inputs []ports.InputRecord) error {
			if err := validate(fenced, current, cmd); err != nil {
				return err
			}
			// This is a prefix copy, before there is a native turn to grant.
			if err := n.Runtime.SyncStandalone(fenced, current, inputs, ports.TaskLease{}); err != nil {
				return err
			}
			if entry.RunID == nil {
				if err := n.Journal.RecordPrepared(fenced, *entry, run); err != nil {
					return err
				}
				entry.RunID = &run
			}
			entered = true
			return issue(fenced)
		})
		refused = !entered && record.Is(err, ports.ErrForbidden)
		return err
	}
	var receipt ports.JSONDocument
	if command.Kind.StandaloneMaintenance() && !command.Kind.LaunchesStandalone() {
		apply := func(c context.Context, current ports.ClusterTask, cmd ports.CommandRecord) error {
			if cmd.State != ports.CommandUnknown || current.Version != cmd.Version || cmd.Digest != command.Digest ||
				current.Placement != task.Placement || current.Spec.Digest != task.Spec.Digest || current.Spec.Base != task.Spec.Base {
				return contract.Error(ports.ErrStaleRequest, &task.Task.ID)
			}
			if err := n.checkPlacement(ctx, current); err != nil {
				return err
			}
			var err error
			receipt, err = n.Runtime.ApplyStandalone(c, current, cmd, nil)
			return err
		}
		if command.Kind == ports.CommandLand {
			err = n.Authority.WithTaskCommandInputs(ctx, request, func(c context.Context, t ports.ClusterTask, cmd ports.CommandRecord, _ []ports.InputRecord) error {
				return apply(c, t, cmd)
			})
			if errorCode(err) == ports.ErrInputPending {
				entry.Receipt, err = failureReceipt(ports.ErrInputPending)
				if err != nil {
					return command, err
				}
				return n.finish(ctx, request.Lease, task, *entry, ports.EffectNotIssued)
			}
		} else {
			err = n.Authority.WithTaskCommandFence(ctx, request, apply)
		}
	} else if record.RequiresDecisionGrant(command.Kind) && !command.Kind.LaunchesStandalone() {
		// A decision can be revoked between journal reservation and the
		// host write. Keep journal reconciliation outside this effect fence.
		err = admission.Prepare(ctx, func(c context.Context) error {
			var effectErr error
			receipt, effectErr = n.Runtime.ApplyStandalone(c, task, command, &admission)
			return effectErr
		})
	} else {
		receipt, err = n.Runtime.ApplyStandalone(ctx, task, command, &admission)
	}
	if err != nil {
		if refused && record.RequiresDecisionGrant(command.Kind) {
			// No final node write has started. Retain the negative receipt
			// so renewed grants cannot turn this command into another attempt.
			entry.Receipt, err = record.DeniedCommandResult()
			if err != nil {
				return command, err
			}
			return n.finish(ctx, request.Lease, task, *entry, ports.EffectNotIssued)
		}
		if sub, e := successorSubmit(task, command); e != nil || sub != nil {
			return command, err
		}
		if command.Kind.LaunchesStandalone() && (errorCode(err) == ports.ErrRuntimeDraining || errorCode(err) == ports.ErrNotResumable) {
			return n.settleRetained(ctx, request.Lease, task, *entry)
		}
		return command, err
	}
	if (command.Kind == ports.CommandSubmit || command.Kind == ports.CommandResume) && entry.RunID == nil {
		return command, contract.Error(ports.ErrRequestUnresolved, &task.Task.ID)
	}
	entry.Receipt = receipt
	return n.finish(ctx, request.Lease, task, *entry, ports.EffectApplied)
}

func (n *Node) finish(ctx context.Context, l ports.TaskLease, t ports.ClusterTask, j ports.JournalEntry, state ports.EffectState) (ports.CommandRecord, error) {
	cmd := j.Command
	var receipt ports.Envelope[ports.JSONDocument]
	if json.Unmarshal(j.Receipt, &receipt) != nil || receipt.SchemaVersion != ports.EnvelopeVersion ||
		receipt.OK != (receipt.Error == nil) || (state == ports.EffectNotIssued && receipt.OK) {
		return cmd, contract.Error(ports.ErrInvalidEvidence, &t.Task.ID)
	}
	if err := n.Journal.FinishCommand(ctx, j); err != nil {
		return cmd, err
	}
	cmd.State = ports.CommandFailed
	if receipt.OK {
		cmd.State = ports.CommandAcknowledged
	}
	cmd.Result = j.Receipt
	view, err := n.Runtime.InspectStandalone(ctx, t)
	if err != nil {
		return cmd, err
	}
	err = n.Authority.SettleCommand(ctx, ports.ClusterSettlement{Lease: l, Command: &cmd, Snapshot: &view})
	return cmd, err
}

func (n *Node) settleRetained(ctx context.Context, l ports.TaskLease, t ports.ClusterTask, j ports.JournalEntry) (ports.CommandRecord, error) {
	if j.State == ports.EffectApplied {
		return n.finish(ctx, l, t, j, ports.EffectApplied)
	}
	state, run, receipt, err := n.Runtime.ReconcileStandalone(ctx, t, j)
	if err != nil {
		return j.Command, err
	}
	switch state {
	case ports.EffectApplied, ports.EffectNotIssued, ports.EffectRejected:
	default:
		return j.Command, contract.Error(ports.ErrRequestUnresolved, &t.Task.ID)
	}
	if j.RunID != nil && !record.Equal(j.RunID, run) {
		return j.Command, contract.Error(ports.ErrBindingChanged, &t.Task.ID)
	}
	if j.RunID == nil && run != nil {
		if err = n.Journal.RecordPrepared(ctx, j, *run); err != nil {
			return j.Command, err
		}
		j.RunID = run
	}
	j.Receipt = receipt
	return n.finish(ctx, l, t, j, state)
}

func (n *Node) Reconcile(ctx context.Context, binding ports.NodeBinding, l ports.TaskLease) (ports.StatusView, error) {
	var out ports.StatusView
	if err := n.verifyBinding(binding, false); err != nil {
		return out, err
	}
	if n.Authority == nil {
		return out, contract.Error(ports.ErrClusterTaskConfigRequired, nil)
	}
	lock, err := n.Journal.LockTask(ctx, l.TaskID)
	if err != nil {
		return out, err
	}
	defer lock.Release()
	t, err := n.Authority.FenceTask(ctx, l, &binding)
	if err != nil {
		return out, err
	}
	if err = n.checkPlacement(ctx, t); err != nil {
		return out, err
	}
	if n.ReconcileExecutor != nil {
		if err = n.ReconcileExecutor(ctx, t); err != nil {
			return out, err
		}
	}
	cmd, err := n.Authority.PendingCommand(ctx, t.Task.ID)
	if err != nil {
		return out, err
	}
	if t.Successor && cmd != nil && cmd.State == ports.CommandUnknown && cmd.Kind.LaunchesStandalone() {
		sub, e := successorSubmit(t, *cmd)
		if e != nil {
			return out, e
		}
		if sub != nil {
			if e = n.SuccessorReady(ctx, binding); e != nil {
				return out, e
			}
			req := ports.LeaseCommand{Lease: l, Command: cmd.ID, Node: binding, Version: cmd.Version}
			if _, e = n.applyLocked(ctx, binding, req); e != nil {
				return out, e
			}
			return n.Runtime.InspectStandalone(ctx, t)
		}
	}
	if cmd != nil && cmd.State == ports.CommandUnknown {
		req := ports.LeaseCommand{Lease: l, Command: cmd.ID, Node: binding, Version: cmd.Version}
		var entry *ports.JournalEntry
		var retryStop bool
		err = n.Authority.WithTaskCommandFence(ctx, req, func(c context.Context, current ports.ClusterTask, command ports.CommandRecord) error {
			if err := n.checkPlacement(ctx, current); err != nil {
				return err
			}
			if command.Kind.StandaloneMaintenance() || current.Version > command.Version {
				digest, err := contract.ClusterCommandDigest(command.TaskID, string(command.Kind), command.Version, command.Payload)
				if err != nil || digest != command.Digest {
					return contract.Error(ports.ErrInvalidEvidence, &current.Task.ID)
				}
			}
			// Use the current STOP fence even when reading an older command.
			// This path never admits a new launch.
			f := ports.NodeFence{Binding: binding, TaskID: t.Task.ID, Epoch: l.Epoch, Version: cmd.Version}
			if current.Desired == "stop" && current.Version > cmd.Version {
				f.Version = current.Version
			}
			var e error
			entry, e = n.Journal.ReadCommand(c, f, command)
			if e == nil && entry != nil && entry.State != ports.EffectApplied && command.Kind == ports.CommandStop && current.Desired == "stop" && current.Version == command.Version {
				retryStop = true
			}
			if e != nil || entry != nil {
				return e
			}
			// The new lease excludes delayed dispatch and the host lock excludes
			// in-flight admission. Persist explicit no-issue evidence.
			result, e := failureReceipt(ports.ErrLaunchFailed)
			if e != nil {
				return e
			}
			j := ports.JournalEntry{Command: command, Fence: f, LocalTaskID: current.Placement.LocalTaskID}
			j, e = n.Journal.ReserveCommand(c, j)
			if e == nil && command.Kind == ports.CommandStop && current.Version == command.Version {
				entry = &j
				retryStop = current.Desired == "stop" && current.Version == command.Version
				return nil
			}
			if e == nil {
				j.Receipt = result
				e = n.Journal.FinishCommand(c, j)
			}
			if e == nil {
				j.State = ports.EffectApplied
				entry = &j
			}
			return e
		})
		if err != nil {
			return out, err
		}
		if entry != nil {
			if retryStop {
				// A retained STOP may already have committed the expected-run flag.
				// Re-observe it under the host lock before invoking the idempotent effect.
				state, _, doc, e := n.Runtime.ReconcileStandalone(ctx, t, *entry)
				if e != nil {
					return out, e
				}
				if state == ports.EffectApplied {
					entry.Receipt = doc
				} else {
					entry.Receipt, err = n.Runtime.ApplyStandalone(ctx, t, *cmd, nil)
					if err != nil {
						return out, err
					}
				}

				if _, err = n.finish(ctx, l, t, *entry, ports.EffectApplied); err != nil {
					return out, err
				}
			} else {
				if _, err = n.settleRetained(ctx, l, t, *entry); err != nil && errorCode(err) != ports.ErrRequestUnresolved {
					return out, err
				}
			}
		}
	}
	err = n.Authority.WithStandaloneInputs(ctx, l, binding, func(c context.Context, current ports.ClusterTask, inputs []ports.InputRecord) error {
		if err := n.checkPlacement(ctx, current); err != nil {
			return err
		}
		f := ports.NodeFence{Binding: binding, TaskID: l.TaskID, Epoch: l.Epoch, Version: current.Version}
		if err := n.Journal.RecordFence(c, f); err != nil {
			return err
		}
		t = current
		return n.Runtime.SyncStandalone(c, current, inputs, l)
	})
	if err != nil {
		return out, err
	}
	out, err = n.Runtime.InspectStandalone(ctx, t)
	if err != nil {
		return out, err
	}
	if t.Desired == "run" && t.Placement.Reserved && out.Task.Blocker != nil && *out.Task.Blocker == ports.ErrHostFinalizationPending {
		if err = n.Runtime.FinalizeStandalone(ctx, t, l); err != nil {
			return out, err
		}
		out, err = n.Runtime.InspectStandalone(ctx, t)
	}

	return out, err
}

func failureReceipt(code ports.ErrorCode) (ports.JSONDocument, error) {
	api, err := canonicalStruct(contract.Error(code, nil))
	if err != nil {
		return nil, err
	}
	return contract.Encode(map[string]any{"schema_version": ports.EnvelopeVersion, "ok": false, "data": nil, "error": api})
}

func (n *Node) Evidence(ctx context.Context, binding ports.NodeBinding, r ports.NodeEvidenceRequest) (ports.NodeEvidence, error) {
	if err := n.verifyBinding(binding, false); err != nil {
		return ports.NodeEvidence{}, err
	}
	t, err := n.Authority.ClusterTask(ctx, r.TaskID)
	if err != nil {
		return ports.NodeEvidence{}, err
	}
	if err = n.checkPlacement(ctx, t); err != nil {
		return ports.NodeEvidence{}, err
	}
	if err := n.bindRunTimeline(&r, t.Task); err != nil {
		return ports.NodeEvidence{}, err
	}
	return n.Runtime.EvidenceStandalone(ctx, t, r)
}
