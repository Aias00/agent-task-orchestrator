package runtime

import (
	"context"
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func (r *execution) recordChildStart(ctx context.Context, group ports.ProcessGroup, launch *ports.WorkerLaunchEnvironment) error {
	if err := r.cleanup(ctx); err != nil {
		return err
	}
	r.children.Lock()
	defer r.children.Unlock()
	if r.group != nil || group.Leader.Birth == "" || group.PGID != group.Leader.PID {
		return invalid(ports.ErrBindingChanged)
	}
	call, cancel := short(ctx)
	defer cancel()
	var err error
	if ledger, ok := r.engine.Runs.(ports.RunProcessEvidenceTx); ok {
		err = ledger.RecordRunChild(call, r.binding, group.Leader, launch)
	} else {
		err = r.engine.Runs.RecordChild(call, r.binding, &group.Leader)
	}
	if err != nil {
		return err
	}
	r.group, r.launched = &group, true
	r.descendants.start()
	r.verificationUnissued = false
	return nil
}

func (r *execution) recordWorkerWitness(ctx context.Context, group ports.ProcessGroup, witness ports.WorkerEnvironmentWitness) error {
	r.children.Lock()
	defer r.children.Unlock()
	if r.group == nil || r.group.Leader != group.Leader || r.group.PGID != group.PGID {
		return invalid(ports.ErrBindingChanged)
	}
	return r.event(ctx, ports.WorkerEnvironmentEvent, ports.RunProcessEvent{
		Version: 1, Scope: contract.RunEnvironmentScope(r.binding.Task, r.binding.RunID), Attempt: r.binding.Attempt,
		Fingerprint: contract.RunProcessFingerprint(r.binding.RunID, group.Leader), Witness: &witness,
	})
}

type environmentEvidence struct {
	view           ports.RunEnvironment
	runKind        ports.RunKind
	groups         map[ports.EventID]int
	workerForStart map[ports.EventID]int
	current        ports.EventID
	fingerprint    ports.SHA256
	policyObserved bool
	snapshotError  error
}

func newEnvironment(task ports.TaskRecord, run ports.RunRecord) *environmentEvidence {
	declared := contract.DeclaredRunEnvironment(task.Spec.Contract)
	sha := contract.RunEnvironmentPolicySHA(declared)
	return &environmentEvidence{
		runKind: run.Kind,
		view: ports.RunEnvironment{
			Scope: contract.RunEnvironmentScope(task.Summary.Task, run.Binding.RunID),
			Evidence: ports.RunEnvironmentEvidence{Version: 1, RunID: run.Binding.RunID, Declared: declared,
				PolicySHA256: sha, SamplingStatus: "unavailable", ObservedScope: "unknown", Cleanup: "unknown",
				Attempts: []ports.WorkerEnvironment{}, CleanupGroups: []ports.ProcessCleanup{}},
		},
		groups: map[ports.EventID]int{}, workerForStart: map[ports.EventID]int{},
	}
}

// ReadRunEnvironment projects just the requested run's ledger. A historical
// run needs its own policy declaration because the task spec can change.
func ReadRunEnvironment(ctx context.Context, rows ports.TaskRows, task ports.TaskRecord, run ports.RunRecord, historical bool) (*ports.RunEnvironment, error) {
	evidence := newEnvironment(task, run)
	err := readEvents(ctx, rows, task.Summary.Task.ID, func(event ports.Event) {
		if event.Ref.RunID != nil && *event.Ref.RunID == run.Binding.RunID {
			evidence.observe(event)
		}
	})
	if err != nil {
		return nil, err
	}
	if evidence.snapshotError != nil {
		return nil, evidence.snapshotError
	}
	if historical && !evidence.policyObserved {
		return nil, contract.Error(ports.ErrNotFound, nil)
	}
	return evidence.finish(run), nil
}

func (r *environmentEvidence) observe(event ports.Event) {
	if event.Kind == ports.RunEnvironmentSnapshotEvent {
		receipt, err := contract.ReadRunEnvironmentSnapshot(event.Detail, r.view.Scope, r.view.Evidence.RunID)
		if err != nil || r.view.Evidence.Snapshot != nil || receipt.Snapshot.Kind != r.runKind {
			r.snapshotError = invalid(ports.ErrInvalidEvidence)
			return
		}
		view := &r.view.Evidence
		view.Snapshot, view.SnapshotSHA256 = &receipt.Snapshot, receipt.Digest
		view.Declared = receipt.Snapshot.Declared
		view.PolicySHA256 = contract.RunEnvironmentPolicySHA(view.Declared)
		r.policyObserved = true
		return
	}
	switch event.Kind {
	case ports.RunEnvironmentSamplingEvent, ports.RunChildStartedEvent, ports.RunChildCleanupEvent, ports.RunChildRecoveryEvent, ports.WorkerEnvironmentEvent:
	default:
		return
	}
	var detail ports.RunProcessEvent
	if json.Unmarshal(event.Detail, &detail) != nil || detail.Scope != r.view.Scope || detail.Version != 1 {
		return
	}
	view := &r.view.Evidence
	switch event.Kind {
	case ports.RunEnvironmentSamplingEvent:
		if detail.Declared != nil && view.Snapshot == nil {
			view.Declared = *detail.Declared
			view.PolicySHA256 = contract.RunEnvironmentPolicySHA(view.Declared)
			r.policyObserved = true
		}
		if view.SamplingStatus == "unavailable" {
			view.SamplingStatus = "not_sampled"
		}
	case ports.RunChildStartedEvent:
		if !contract.ValidSHA(detail.Fingerprint) {
			return
		}
		ref := event.Ref.ID
		r.groups[ref] = len(view.CleanupGroups)
		view.CleanupGroups = append(view.CleanupGroups, ports.ProcessCleanup{ProcessIdentityRef: ref, Disposition: ports.ProcessUnknown})
		view.ObservedScope, view.SamplingStatus = "process", "sampled"
		r.current, r.fingerprint = ref, detail.Fingerprint
		if detail.Launch != nil && detail.Attempt > 0 {
			r.workerForStart[ref] = len(view.Attempts)
			view.Attempts = append(view.Attempts, ports.WorkerEnvironment{
				Attempt: detail.Attempt, ProcessIdentityRef: ref, Launch: *detail.Launch,
			})
		}
	case ports.WorkerEnvironmentEvent:
		idx, ok := r.workerForStart[r.current]
		if ok && detail.Fingerprint == r.fingerprint && detail.Attempt == view.Attempts[idx].Attempt && detail.Witness != nil {
			view.Attempts[idx].Witness = detail.Witness
			view.Attempts[idx].WitnessRef = event.Ref.ID
		}
	case ports.RunChildCleanupEvent, ports.RunChildRecoveryEvent:
		idx, ok := r.groups[detail.Start]
		if !ok {
			return
		}
		group := &view.CleanupGroups[idx]
		if event.Kind == ports.RunChildRecoveryEvent {
			group.RecoveryObservation = &ports.ProcessRecoveryObservation{
				Disposition: detail.Disposition, Source: detail.Source, EvidenceRef: event.Ref.ID,
			}
			return
		}
		group.Disposition, group.Source, group.EvidenceRef = detail.Disposition, detail.Source, event.Ref.ID
		if r.current == detail.Start && (detail.Disposition == ports.ProcessExited || detail.Disposition == ports.ProcessAbsent) {
			r.current = 0
		}
	}
}

func (r *environmentEvidence) finish(run ports.RunRecord) *ports.RunEnvironment {
	view := &r.view.Evidence
	if run.State != ports.RunSettled || run.Child != nil || len(view.CleanupGroups) == 0 {
		return &r.view
	}
	for _, group := range view.CleanupGroups {
		if group.Disposition != ports.ProcessExited && group.Disposition != ports.ProcessAbsent {
			return &r.view
		}
	}
	view.Cleanup = "released"
	return &r.view
}
