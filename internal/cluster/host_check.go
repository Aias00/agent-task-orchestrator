package cluster

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/task"
	"github.com/Aias00/agent-task-orchestrator/internal/verification"
)

type hostCheckFence struct {
	Task   *ports.TaskLease
	Member *ports.ParentFence
}

type hostCheckKey struct {
	Source ports.NodeBinding
	Site   ports.NodeBinding
	Task   ports.TaskID
	Run    ports.RunID
	Open   ports.EventID
	Lease  ports.EventID
	Plan   ports.SHA256
}

type checkCandidateBytes struct {
	Visible []byte
	Staged  []byte
	Pack    []byte
	Modes   map[string]uint32
}

type checkTransferManifest struct {
	Key    hostCheckKey
	Repo   ports.RepoAlias
	Open   ports.EventRef
	Plan   ports.HostCheckPlan
	Lease  ports.HostCheckLease
	Commit bool
	Links  []string
}

type checkTransfer struct {
	checkTransferManifest
	Hash  ports.SHA256
	Bytes checkCandidateBytes
}

type hostCheckRequest struct {
	Operation string
	Fence     *hostCheckFence
	Repo      ports.RepoAlias
	Base      ports.GitOID
	Key       hostCheckKey
	Site      ports.NodeBinding
	Probe     *ports.HostCheckProbe
	Transfer  *checkTransfer
	Manifest  *checkTransferManifest `json:",omitempty"`
	Recovery  ports.ErrorCode        `json:",omitempty"`
	Upload    *checkUpload
	Report    *ports.HostCheckReport
}

type hostCheckResponse struct {
	State    ports.HostCheckHandoffState
	Base     ports.GitOID
	Key      hostCheckKey
	Probe    *ports.HostCheckProbe
	Transfer *checkTransfer
	Report   *ports.HostCheckReport
	Input    *ports.HostCheckInputDraft
	Recovery ports.ErrorCode `json:",omitempty"`
	Expires  *time.Time      `json:",omitempty"`
}

type hostCheckRPC interface {
	HostCheck(context.Context, ports.NodeBinding, hostCheckRequest) (hostCheckResponse, error)
}

type hostCheckStore interface {
	ports.TaskRows
	ports.HostCheckHandoffTx
	ports.HostCheckPlacementTx
}

// NodeHostChecks keeps the running process at its execution node. The
// controller renews its permission to run by polling through the source fence.
type NodeHostChecks struct {
	Store     hostCheckStore
	Git       *gitops.Repository
	Checks    verification.Checks
	Root      string
	Probe     func(context.Context, string) error
	Locks     ports.HostLocks
	Inspector ports.ProcessInspector
	Lifetime  context.Context
	Continue  func(context.Context, ports.HostCheckHandoffRef, ports.HostCheckActor, ports.HostCheckActor, func(context.Context, ports.HostCheckObjectRef) ([]byte, error)) (ports.ControlReceipt, error)

	mu    sync.Mutex
	jobs  map[hostCheckKey]*hostCheckJob
	gates map[hostCheckKey]chan struct{}

	afterReservationCreated func(hostCheckKey)
}

type hostCheckJob struct {
	hash   ports.SHA256
	expiry time.Time

	mu     sync.Mutex
	pulse  time.Time
	report *ports.HostCheckReport
	err    error
}

func (j *hostCheckJob) finished() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.report != nil || j.err != nil
}

func (j *hostCheckJob) heartbeatRemaining() time.Duration {
	j.mu.Lock()
	defer j.mu.Unlock()
	return time.Until(j.pulse.Add(checkHeartbeat))
}

func checkIdentity(node ports.NodeBinding) ports.HostCheckIdentity {
	return ports.HostCheckIdentity{Principal: "ato-check", Role: ports.ProcessCheck, Node: node}
}

func checkActor(node ports.NodeBinding) ports.HostCheckActor {
	return ports.HostCheckActor{Identity: checkIdentity(node), Capabilities: []ports.CapabilityName{ports.CapabilityExecuteHostCheck}}
}

func checkAuthority(node ports.NodeBinding) ports.HostCheckActor {
	return ports.HostCheckActor{
		Identity:     ports.HostCheckIdentity{Principal: "ato-executor", Role: ports.ProcessExecutor, Node: node},
		Capabilities: []ports.CapabilityName{ports.CapabilityImportHostCheck, ports.CapabilityResumeHostCheck},
	}
}

func isDestinationCheck(operation string) bool {
	switch operation {
	case "upload", "start", "start-upload", "poll":
		return true
	}
	return false
}

func (n *Node) HostCheck(ctx context.Context, node ports.NodeBinding, req hostCheckRequest) (hostCheckResponse, error) {
	var out hostCheckResponse
	if err := n.verifyBinding(node, false); err != nil {
		return out, err
	}
	h := n.HostChecks
	if h == nil {
		return out, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	if isDestinationCheck(req.Operation) {
		return n.destinationCheck(ctx, req)
	}
	switch req.Operation {
	case "probe":
		repo, ok := n.Repositories[req.Repo]
		if !ok || repo.Alias != req.Repo || !contract.ValidOID(req.Base) {
			return out, contract.Error(ports.ErrForbidden, nil)
		}
		if base, err := bundleGitText(ctx, repo.Root, "rev-parse", "--verify", string(req.Base)+"^{commit}"); err != nil || base != string(req.Base) {
			return out, contract.Error(ports.ErrBaseCommitUnavailable, nil)
		}
		p, err := (verification.LocalCheckSite{Identity: checkIdentity(node), Probe: h.Probe}).ProbeLoopback(ctx)
		out.Probe = &p
		return out, err
	case "inspect", "prepare", "receive", "continue", "fail":
		if req.Fence != nil {
			return n.sourceCheck(ctx, req)
		}
	}
	return out, contract.Error(ports.ErrUsage, nil)
}

func (n *Node) sourceCheckBinding(ctx context.Context, f hostCheckFence) (ports.TaskBinding, *ports.RunID, []ports.InputRecord, error) {
	var empty ports.TaskBinding
	if f.Task != nil && f.Member == nil {
		if n.Authority == nil {
			return empty, nil, nil, contract.Error(ports.ErrClusterTaskConfigRequired, &f.Task.TaskID)
		}
		t, err := n.Authority.FenceTask(ctx, *f.Task, &n.Binding)
		if err != nil {
			return empty, nil, nil, err
		}
		if t.Task.ID != f.Task.TaskID {
			return empty, nil, nil, contract.Error(ports.ErrBindingChanged, &f.Task.TaskID)
		}
		if err = n.checkPlacement(t); err != nil {
			return empty, nil, nil, err
		}
		if t.Desired != "run" {
			return empty, nil, nil, contract.Error(ports.ErrStopped, &t.Task.ID)
		}
		inputs, err := n.Authority.ClusterInputs(ctx, t.Task.ID)
		return localBinding(t), nil, inputs, err
	}
	if f.Member != nil && f.Task == nil {
		_, ex, err := n.childView(ctx, n.Binding, *f.Member, false, false)
		if err != nil {
			return empty, nil, nil, err
		}
		return ex.Child.Task, ex.Child.RunID, ex.Inputs, nil
	}
	return empty, nil, nil, contract.Error(ports.ErrUsage, nil)
}

// The sole input beyond the frozen prefix can be the receipt already
// appended by this handoff's authority before an inspect or continue replay.
func matchingHostCheckInput(owner, localID ports.TaskID, h ports.HostCheckHandoff, inputs []ports.InputRecord) bool {
	switch h.State {
	case ports.HostHandoffReceived, ports.HostHandoffImported, ports.HostHandoffContinued:
	default:
		return false
	}
	revision := h.Plan.InputRevision + 1
	if h.Receipt == nil || len(inputs) == 0 || ports.Revision(len(inputs)) != revision {
		return false
	}
	in := inputs[len(inputs)-1]
	req := task.HostCheckInputRequest(localID, h)
	return in.TaskID == owner && in.Revision == revision && in.Origin == ports.Origin("host_check") &&
		in.Actor == h.Plan.Import.Executor.Principal && in.Key == *req.Key && in.Text == req.Text &&
		record.Equal(in.SourceRef, req.SourceRef) && len(in.Materials) == 0 && in.Repair == nil &&
		in.Withdraws == "" && in.Supersedes == ""
}

func (n *Node) sourceCheck(ctx context.Context, req hostCheckRequest) (hostCheckResponse, error) {
	var out hostCheckResponse
	b, run, inputs, err := n.sourceCheckBinding(ctx, *req.Fence)
	if err != nil {
		return out, err
	}
	service := n.HostChecks
	path, err := runtime.WorktreeLockPath(service.Root, b.ID)
	if err != nil {
		return out, err
	}
	if req.Operation == "prepare" || req.Operation == "receive" {
		lock, err := service.Locks.Acquire(ctx, path, false)
		if err != nil {
			return out, err
		}
		defer lock.Release()
	}
	ref := ports.HostCheckHandoffRef{Task: b.ID}
	h, err := service.Store.ReadHostCheckHandoff(ctx, ref)
	if err != nil || h.Plan == nil || h.Open == nil || h.Open.RunID == nil {
		return out, err
	}
	out.State, out.Base = h.State, h.Plan.Candidate.Base
	if h.State == ports.HostHandoffInactive || h.Plan.Offer.Executor.Node != n.Binding ||
		req.Fence.Member != nil && (!record.Equal(h.Plan.Generation, b.Generation) || !record.Equal(h.Plan.ControlEpoch, b.ControlEpoch)) ||
		run != nil && *run != *h.Open.RunID && (h.Continuation == nil || *run != h.Continuation.Run) {
		return out, contract.Error(ports.ErrBindingChanged, &b.ID)
	}
	ref.Open = h.Open.ID
	key := hostCheckKey{Source: n.Binding, Site: h.Plan.Execute.Executor.Node, Task: b.ID,
		Run: *h.Open.RunID, Open: ref.Open, Plan: h.PlanSHA}
	if len(h.Leases) > 0 {
		key.Lease = h.Leases[len(h.Leases)-1].Event.ID
	}
	out.Key = key
	if key.Lease != 0 && h.State != ports.HostHandoffContinued {
		if req.Operation == "fail" && (req.Key != key || !validHostCheckRecovery(req.Recovery) || req.Recovery == ports.ErrInputPending ||
			h.State != ports.HostHandoffClaimed && h.State != ports.HostHandoffExpired) {
			return out, contract.Error(ports.ErrBindingChanged, &b.ID)
		}
		out.Recovery, err = service.checkRecovery(key, req.Operation == "fail", req.Recovery)
		if err != nil || out.Recovery != "" {
			if err == nil && req.Operation != "inspect" && req.Operation != "fail" {
				err = hostCheckRecoveryError(key, out.Recovery)
			}
			return out, err
		}
		// The scheduler needs the expired lease to record terminal recovery.
		// New inputs still fence preparation, receipt recording and continuation.
		if req.Operation == "inspect" && h.State == ports.HostHandoffExpired {
			return out, nil
		}
	}
	inputOwner := b.ID
	if req.Fence.Task != nil {
		inputOwner = req.Fence.Task.TaskID
	}
	replay := (req.Operation == "inspect" || req.Operation == "continue") && matchingHostCheckInput(inputOwner, b.ID, h, inputs)
	if req.Operation == "inspect" && (h.State == ports.HostHandoffReceived || h.State == ports.HostHandoffImported) {
		if err := verification.VerifyHostCheckReceipt(ctx, h, nil); err != nil {
			return out, err
		}
		in := &ports.HostCheckInputDraft{Revision: h.Plan.InputRevision,
			Request: task.HostCheckInputRequest(b.ID, h), Actor: h.Plan.Import.Executor.Principal}
		if len(inputs) > int(in.Revision) && !replay {
			out.Recovery, err = service.checkRecovery(key, true, ports.ErrInputPending)
			return out, err
		}
		out.Input = in
	}
	if ports.Revision(len(inputs)) != h.Plan.InputRevision && !replay {
		return out, contract.Error(ports.ErrInputPending, &b.ID)
	}

	switch req.Operation {
	case "inspect":
		if h.State == ports.HostHandoffClaimed {
			out.Expires = &h.Leases[len(h.Leases)-1].ExpiresAt
		}
		return out, nil
	case "prepare":
		replay := h.State == ports.HostHandoffClaimed && req.Site == key.Site
		if req.Key != key || !replay && (h.State != ports.HostHandoffPending || req.Probe == nil) ||
			req.Site.Cluster != n.Binding.Cluster || req.Site.Instance == "" {
			return out, contract.Error(ports.ErrBindingChanged, &b.ID)
		}
		if replay {
			return service.prepare(ctx, b, h, key, req.Site, h.Leases[len(h.Leases)-1].Claim.Probe)
		}
		if err := verification.ValidateLoopbackWitness(checkIdentity(req.Site), *req.Probe); err != nil {
			return out, err
		}
		return service.prepare(ctx, b, h, key, req.Site, *req.Probe)
	case "receive":
		if req.Key != key || req.Report == nil || key.Lease == 0 {
			return out, contract.Error(ports.ErrBindingChanged, &b.ID)
		}
		_, err := service.Store.RecordHostCheckReceipt(ctx, checkActor(key.Site), ref, *req.Report)
		return out, err
	case "continue":
		if req.Key != key || req.Fence.Task == nil || service.Continue == nil {
			return out, contract.Error(ports.ErrBindingChanged, &b.ID)
		}
		// The original authority holds the cluster input and STOP fence.
		// Local run preparation acquires its own exclusive worktree lock.
		err := n.Authority.WithStandaloneInputs(ctx, *req.Fence.Task, n.Binding,
			func(c context.Context, t ports.ClusterTask, inputs []ports.InputRecord) error {
				if t.Desired != "run" {
					return contract.Error(ports.ErrStopped, &b.ID)
				}
				if !matchingHostCheckInput(t.Task.ID, b.ID, h, inputs) {
					return contract.Error(ports.ErrInputPending, &b.ID)
				}
				if err := n.Runtime.SyncStandalone(c, t, inputs, ports.TaskLease{}); err != nil {
					return err
				}
				a := checkAuthority(n.Binding)
				_, err := service.Continue(c, ref, a, a, nil)
				return err
			})
		return out, err
	}
	return out, contract.Error(ports.ErrUsage, &b.ID)
}

func (s *NodeHostChecks) prepare(ctx context.Context, b ports.TaskBinding, h ports.HostCheckHandoff, key hostCheckKey, site ports.NodeBinding, probe ports.HostCheckProbe) (hostCheckResponse, error) {
	var out hostCheckResponse
	row, err := s.Store.Task(ctx, b.ID)
	if err != nil {
		return out, err
	}
	if row.Worktree == nil || row.Stop || row.Spec.Digest != h.Plan.Spec {
		return out, contract.Error(ports.ErrBindingChanged, &b.ID)
	}
	if err := task.ValidateHostCheckPlan(*h.Plan, row.Spec); err != nil {
		return out, err
	}
	if err := task.ValidateMarkedHostChecks(*h.Plan, row.Spec); err != nil {
		return out, err
	}
	wt := runtime.Worktree(*row.Worktree)
	wt.Task.Node = &key.Source
	if b.Kind == ports.ChildTask || b.Kind == ports.FinalTask {
		checkout := ports.TaskID(filepath.Base(wt.Path))
		wt.Task.LocalTaskID = &checkout
	}
	candidate, err := verification.ObserveHostCheckCandidate(ctx, s.Git, wt)
	if err != nil {
		return out, err
	}
	if candidate != h.Plan.Candidate {
		return out, contract.Error(ports.ErrProductChanged, &b.ID)
	}
	bytes := checkCandidateBytes{}
	if site != key.Source {
		bytes.Visible, bytes.Staged, err = s.Git.CheckCandidatePatch(ctx, wt,
			ports.Product{ID: ports.ProductID("product-" + string(candidate.SourceSHA)), Base: wt.Base, Branch: wt.Ref})
		if err != nil {
			return out, err
		}
		if candidate.Head != candidate.Base {
			if _, err := bundleGitText(ctx, wt.Path, "merge-base", "--is-ancestor", string(candidate.Base), string(candidate.Head)); err != nil {
				return out, contract.Error(ports.ErrProductChanged, &b.ID)
			}
			revs := []byte(string(candidate.Head) + "\n^" + string(candidate.Base) + "\n")
			bytes.Pack, err = bundleGit(ctx, wt.Path, revs, (4<<20)-len(bytes.Visible)-len(bytes.Staged),
				"pack-objects", "--stdout", "--revs", "--no-reuse-delta")
			if err != nil {
				return out, err
			}
		}
		bytes.Modes, err = s.Git.CheckCandidateModes(ctx, wt)
		if err != nil {
			return out, err
		}
		current, err := verification.ObserveHostCheckCandidate(ctx, s.Git, wt)
		if err != nil {
			return out, err
		}
		if current != candidate {
			return out, contract.Error(ports.ErrProductChanged, &b.ID)
		}
	}
	ref := ports.HostCheckHandoffRef{Task: b.ID, Open: key.Open}
	var lease ports.HostCheckLease
	if h.State == ports.HostHandoffClaimed {
		lease = h.Leases[len(h.Leases)-1]
	} else {
		if time.Since(probe.At) > checkHeartbeat || time.Until(probe.At) > checkHeartbeat {
			return out, contract.Error(ports.ErrHostCheckCapabilityMissing, &b.ID)
		}
		h, err = s.Store.PlaceHostCheck(ctx, checkAuthority(key.Source), ref, key.Plan, checkIdentity(site), probe)
		if err != nil {
			return out, err
		}
		var fresh bool
		lease, fresh, err = s.Store.ClaimHostCheckHandoff(ctx, checkActor(site), ref, ports.HostCheckClaim{
			Key: "execute", PlanSHA: h.PlanSHA, Probe: probe, TTL: time.Hour,
		})
		if err != nil {
			return out, err
		}
		if !fresh {
			return out, contract.Error(ports.ErrExecutionUnknown, &b.ID)
		}
	}
	key.Site, key.Plan, key.Lease = site, h.PlanSHA, lease.Event.ID
	transfer := &checkTransfer{checkTransferManifest: checkTransferManifest{Key: key, Repo: b.Repository.Alias, Open: *h.Open, Plan: *h.Plan, Lease: lease,
		Commit: row.Spec.Contract.CommitOnCompletion, Links: row.Spec.SharedEnvironmentLinks}, Bytes: bytes}
	transfer.Hash, err = transfer.digest()
	return hostCheckResponse{State: ports.HostHandoffClaimed, Key: key, Transfer: transfer}, err
}

func (t checkTransfer) digest() (ports.SHA256, error) {
	t.Hash = ""
	doc, err := json.Marshal(t)
	return contract.SHA256(doc), err
}

func (t checkTransfer) validate(node ports.NodeBinding) error {
	hash, err := t.digest()
	if err != nil {
		return err
	}
	if hash != t.Hash || len(t.Bytes.Visible)+len(t.Bytes.Staged)+len(t.Bytes.Pack) > 4<<20 {
		return contract.Error(ports.ErrInvalidEvidence, &t.Key.Task)
	}
	return t.checkTransferManifest.validate(node)
}

func (t checkTransferManifest) validate(node ports.NodeBinding) error {
	plan, err := record.JSON(t.Plan)
	if err != nil {
		return err
	}
	k, p, l := t.Key, t.Plan, t.Lease
	if k.Site != node || k.Source.Cluster != node.Cluster || k.Source.Instance == "" ||
		k.Plan != record.Digest([]byte(plan)) || t.Open.TaskID != k.Task || !record.Equal(t.Open.RunID, &k.Run) ||
		t.Open.ID != k.Open || !record.Equal(p.Dispatch.RunID, &k.Run) || p.Dispatch.TaskID != k.Task ||
		p.Offer.Executor.Node != k.Source || p.Execute.Executor != checkIdentity(node) ||
		l.Executor != checkIdentity(node) || l.Claim.PlanSHA != k.Plan || l.Event.ID != k.Lease ||
		l.Event.TaskID != k.Task || !record.Equal(l.Event.RunID, &k.Run) ||
		t.Open.SourceInstance != p.Dispatch.SourceInstance || l.Event.SourceInstance != t.Open.SourceInstance ||
		k.Open <= 0 || k.Lease <= k.Open || !contract.ValidID(string(k.Task), "task") ||
		!contract.ValidID(string(k.Run), "run") || !task.ValidHostCandidate(p.Candidate) ||
		p.Candidate.Head == "" || p.Candidate.SourceSHA == "" || l.ExpiresAt.Sub(l.ClaimedAt) != time.Hour {
		return contract.Error(ports.ErrInvalidEvidence, &k.Task)
	}
	return verification.ValidateLoopbackWitness(l.Executor, l.Claim.Probe)
}

// Serialize publication and poll authorization for a single lease. The
// watchdog never waits for this gate or the authority behind it.
func (s *NodeHostChecks) lockCheck(ctx context.Context, key hostCheckKey) (func(), error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		s.mu.Lock()
		gate := s.gates[key]
		if gate == nil {
			gate = make(chan struct{})
			if s.gates == nil {
				s.gates = make(map[hostCheckKey]chan struct{})
			}
			s.gates[key] = gate
			s.mu.Unlock()
			return func() {
				s.mu.Lock()
				delete(s.gates, key)
				close(gate)
				s.mu.Unlock()
			}, nil
		}
		s.mu.Unlock()
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (s *NodeHostChecks) start(ctx context.Context, repos map[ports.RepoAlias]ports.Repository, node ports.NodeBinding, transfer *checkTransfer, authorize func() error, dispatch func(context.Context, func(context.Context) error) error) error {
	repo, ok := repos[transfer.Repo]
	if !ok || repo.Alias != transfer.Repo {
		return contract.Error(ports.ErrForbidden, nil)
	}
	probe, err := (verification.LocalCheckSite{Identity: checkIdentity(node), Probe: s.Probe}).ProbeLoopback(ctx)
	if err != nil {
		return err
	}
	if probe.State != ports.ObservationWitnessed {
		return contract.Error(ports.ErrHostCheckCapabilityMissing, &transfer.Key.Task)
	}
	unlock, err := s.lockCheck(ctx, transfer.Key)
	if err != nil {
		return err
	}
	defer unlock()
	if err := authorize(); err != nil {
		return err
	}
	s.mu.Lock()
	now := time.Now()
	for key, job := range s.jobs {
		if now.After(job.expiry) && job.finished() {
			delete(s.jobs, key)
		}
	}
	prior := s.jobs[transfer.Key]
	s.mu.Unlock()
	if prior != nil {
		if prior.hash != transfer.Hash {
			return contract.Error(ports.ErrRequestConflict, &transfer.Key.Task)
		}
		return nil
	}
	if err := s.reserve(*transfer); err != nil {
		return err
	}
	// Reservation publication can block. Recheck the fence and manifest
	// before handing execution to the node lifetime. Retain the claim so
	// recovery can resolve it without ever dispatching this lease again.
	pulse := time.Now()
	if err := authorize(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if time.Since(pulse) >= checkHeartbeat {
		return contract.Error(ports.ErrExecutionUnknown, &transfer.Key.Task)
	}
	job := &hostCheckJob{hash: transfer.Hash, pulse: pulse, expiry: transfer.Lease.ExpiresAt}
	s.mu.Lock()
	if s.jobs == nil {
		s.jobs = make(map[hostCheckKey]*hostCheckJob)
	}
	s.jobs[transfer.Key] = job
	s.mu.Unlock()
	lifetime := s.Lifetime
	if lifetime == nil {
		lifetime = context.Background()
	}
	go func() {
		call, cancel := context.WithDeadline(lifetime, job.expiry)
		defer cancel()
		go job.watchHeartbeat(call, cancel)
		exec := &hostCheckExec{Exec: s.Checks.Exec, withDispatch: dispatch}
		hooks := s.jobHooks(transfer.Key, func(context.Context) (bool, error) {
			return job.heartbeatRemaining() <= 0, exec.dispatchErr
		})
		report, err := s.run(call, repo, *transfer, hooks, exec)
		if err != nil {
			cleanup, stop := context.WithTimeout(context.WithoutCancel(call), 5*time.Second)
			if cleanupErr := s.reapCheckProcess(cleanup, transfer.Key); cleanupErr != nil {
				err = cleanupErr
			} else if !validHostCheckRecovery(errorCode(err)) {
				err = contract.Error(ports.ErrExecutionUnknown, &transfer.Key.Task)
			}
			stop()
		}
		if call.Err() != nil && errorCode(err) != ports.ErrCleanupBlocked {
			err = contract.Error(ports.ErrExecutionUnknown, &transfer.Key.Task)
		}
		if writeErr := s.saveCheckResult(transfer.Key, report, err); writeErr != nil && errorCode(err) != ports.ErrCleanupBlocked {
			err = contract.Error(ports.ErrExecutionUnknown, &transfer.Key.Task)
		}
		job.mu.Lock()
		defer job.mu.Unlock()
		if err == nil {
			job.report = &report
		}
		job.err = err
	}()
	return nil
}

const checkHeartbeat = 30 * time.Second

// Bound checkout preparation and lock acquisition as well as the check process.
func (j *hostCheckJob) watchHeartbeat(ctx context.Context, cancel context.CancelFunc) {
	for {
		remaining := j.heartbeatRemaining()
		if remaining <= 0 {
			cancel()
			return
		}
		timer := time.NewTimer(remaining)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (s *NodeHostChecks) poll(ctx context.Context, node ports.NodeBinding, key hostCheckKey, authorize func(*checkTransferManifest) error) (hostCheckResponse, error) {
	if key.Site != node || key.Lease <= key.Open {
		return hostCheckResponse{}, contract.Error(ports.ErrLeaseLost, &key.Task)
	}
	unlock, err := s.lockCheck(ctx, key)
	if err != nil {
		return hostCheckResponse{}, err
	}
	defer unlock()
	// A poll can read the journal once start has published the claim and
	// registered the job, or left a durable claim for recovery.
	s.mu.Lock()
	job := s.jobs[key]
	s.mu.Unlock()
	manifest, err := s.reservedManifest(key)
	if err != nil {
		return hostCheckResponse{}, err
	}
	if manifest == nil {
		if job != nil {
			return hostCheckResponse{}, contract.Error(ports.ErrCleanupBlocked, &key.Task)
		}
		return s.restoreCheckResult(ctx, key)
	}
	// Capture the renewal time after waiting for the key, before the final
	// authority read. Time spent waiting on that read grants no extra lease.
	pulse := time.Now()
	if err := authorize(manifest); err != nil {
		return hostCheckResponse{}, err
	}
	if job == nil {
		// A published claim prevents start from creating a new job for this key.
		return s.restoreCheckResult(ctx, key)
	}
	job.mu.Lock()
	defer job.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return hostCheckResponse{}, err
	}
	now := time.Now()
	if job.report == nil && job.err == nil && now.Before(job.expiry) && now.Before(job.pulse.Add(checkHeartbeat)) {
		job.pulse = pulse
	}
	return hostCheckResponse{State: ports.HostHandoffClaimed, Key: key, Report: job.report}, job.err
}

func (s *NodeHostChecks) run(ctx context.Context, repo ports.Repository, t checkTransfer, hooks ports.ExecHooks, exec *hostCheckExec) (receipt ports.HostCheckReport, runErr error) {
	var out ports.HostCheckReport
	h := ports.HostCheckHandoff{State: ports.HostHandoffClaimed, Open: &t.Open, Plan: &t.Plan, PlanSHA: t.Key.Plan, Leases: []ports.HostCheckLease{t.Lease}}
	checks := s.Checks
	if checks.Exec == nil {
		return out, contract.Error(ports.ErrUnsupportedCapability, &t.Key.Task)
	}
	checks.Exec = exec
	if t.Key.Site == t.Key.Source {
		path, err := runtime.WorktreeLockPath(s.Root, t.Key.Task)
		if err != nil {
			return out, err
		}
		lock, err := s.Locks.Acquire(ctx, path, true)
		if err != nil {
			return out, err
		}
		defer lock.Release()
		stop := hooks.Stop
		hooks.Stop = func(ctx context.Context) (bool, error) {
			current, err := s.Store.ReadHostCheckHandoff(ctx, ports.HostCheckHandoffRef{Task: t.Key.Task, Open: t.Key.Open})
			if err != nil || current.State != ports.HostHandoffClaimed {
				return true, err
			}
			return stop(ctx)
		}
		checks.Handoffs, checks.Tasks = s.Store, s.Store
		return (verification.LocalCheckSite{Checks: checks, Identity: checkIdentity(t.Key.Site)}).
			ExecuteHandoff(ctx, ports.HostCheckHandoffRef{Task: t.Key.Task, Open: t.Key.Open}, t.Lease, hooks)
	}
	dir, err := os.MkdirTemp(s.Root, "host-check-")
	if err != nil {
		return out, err
	}
	defer func() {
		if errorCode(runErr) != ports.ErrCleanupBlocked {
			_ = os.RemoveAll(dir)
		}
	}()
	// The receiver has no source paths. All paths and repository objects used
	// for checkout come from the destination's registered repository.
	spec := ports.FrozenSpec{Base: t.Plan.Candidate.Base, Digest: t.Plan.Spec, SharedEnvironmentLinks: t.Links,
		Contract: ports.WorkerContract{CommitOnCompletion: t.Commit}}
	git, private, err := gitops.NewCheckCandidateRepository(ctx, dir, repo, spec)
	if err != nil {
		return out, err
	}
	if len(t.Bytes.Pack) != 0 {
		if err := boundPack(t.Bytes.Pack, len(t.Plan.Candidate.Head)/2); err != nil {
			return out, err
		}
		if _, err = bundleGit(ctx, private.Root, t.Bytes.Pack, 4096, "index-pack", "--stdin", "--strict"); err != nil {
			return out, contract.Error(ports.ErrInvalidEvidence, &t.Key.Task)
		}
	}
	// Populate the usual host-local ignored dependency links from the
	// destination. The source's links are excluded from the artifact.
	for _, name := range t.Links {
		if !slices.Contains([]string{".venv", "venv", "node_modules"}, name) {
			return out, contract.Error(ports.ErrInvalidEvidence, &t.Key.Task)
		}
		source := filepath.Join(repo.Root, name)
		if _, err := os.Stat(source); err == nil {
			if err := os.Symlink(source, filepath.Join(private.Root, name)); err != nil {
				return out, err
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return out, err
		}
	}
	spec.Repo = private
	wt, err := git.Create(ctx, ports.TaskBinding{ID: t.Key.Task, Repository: private, Node: &t.Key.Site}, spec)
	if err != nil {
		return out, err
	}
	if err := git.ApplyCheckCandidate(ctx, wt, t.Plan.Candidate.Head, t.Bytes.Visible, t.Bytes.Staged); err != nil {
		return out, err
	}
	if err := git.RestoreCheckCandidateModes(ctx, wt, t.Bytes.Modes); err != nil {
		return out, err
	}
	checks.Products = git
	return checks.ExecuteFrozenHostCheck(ctx, h, t.Lease, wt, hooks)
}

// The native executor calls Stop after Started and immediately before releasing
// its launch gate. Keep the authority fence through Dispatched, which follows
// the gate write, and release it on a launch failure as well.
type hostCheckExec struct {
	ports.Exec
	withDispatch func(context.Context, func(context.Context) error) error
	dispatchErr  error
}

func (e *hostCheckExec) Run(ctx context.Context, req ports.ExecRequest, hooks ports.ExecHooks) (ports.ProcessResult, error) {
	started, stop, dispatched := hooks.Started, hooks.Stop, hooks.Dispatched
	gated := false
	hooks.Started = func(group ports.ProcessGroup) error {
		gated = true
		return started(group)
	}
	release := make(chan struct{})
	done := make(chan error, 1)
	var releaseFence func()
	hooks.Stop = func(ctx context.Context) (bool, error) {
		if stopped, err := stop(ctx); stopped || err != nil || !gated || releaseFence != nil {
			return stopped, err
		}
		ready := make(chan context.Context, 1)
		go func() {
			done <- e.withDispatch(ctx, func(fenced context.Context) error {
				ready <- fenced
				select {
				case <-release:
					return fenced.Err()
				case <-fenced.Done():
					return fenced.Err()
				}
			})
		}()
		select {
		case e.dispatchErr = <-done:
			if e.dispatchErr == nil {
				e.dispatchErr = contract.Error(ports.ErrLeaseLost, nil)
			}
			return false, e.dispatchErr
		case fenced := <-ready:
			releaseFence = sync.OnceFunc(func() { close(release) })
			return false, fenced.Err()
		}
	}
	hooks.Dispatched = func(child ports.ProcessIdentity) {
		releaseFence()
		if dispatched != nil {
			dispatched(child)
		}
	}
	result, err := e.Exec.Run(ctx, req, hooks)
	if releaseFence != nil {
		releaseFence()
		e.dispatchErr = <-done
	}
	return result, err
}

// The proxy executes this verification on its authority and returns only a
// decision. Ordinary task and parent reads remain scoped to the source node.
type hostCheckSiteAuthority interface {
	VerifyHostCheckSite(ctx context.Context, source, site ports.NodeBinding, owner ports.PrincipalID, repo ports.RepoAlias) (ports.Repository, error)
}

type hostCheckParentAuthority interface {
	FenceHostCheckParent(context.Context, ports.ParentFence, ports.NodeBinding) (ports.ParentSnapshot, error)
}

type checkSiteRequest struct {
	Fence    hostCheckFence
	Key      hostCheckKey
	Manifest *checkTransferManifest
	Repo     ports.Repository
}

type hostCheckDispatchAuthority interface {
	WithHostCheckDispatch(context.Context, *ports.TaskLease, *ports.ParentFence, ports.NodeBinding, ports.NodeBinding,
		func(context.Context, ports.ClusterTask, ports.ParentSnapshot, ports.Revision, func(ports.PrincipalID, ports.RepoAlias) (ports.Repository, error)) error) error
}

type standaloneCheckRun struct {
	Run          ports.RunID
	Generation   *ports.Generation
	ControlEpoch *ports.Epoch
}

const hostCheckRunField = "host_check_run_binding"

type hostCheckClaim struct {
	Run     ports.RunID
	KeySHA  ports.SHA256
	Expires time.Time
	Version int64
}

func (k hostCheckKey) claimDigest() ports.SHA256 {
	// All fields are scalar IDs or node bindings, so marshaling cannot fail.
	raw, _ := json.Marshal(k)
	return contract.SHA256(raw)
}

func (n *Node) destinationCheck(ctx context.Context, req hostCheckRequest) (hostCheckResponse, error) {
	var out hostCheckResponse
	key, manifest := req.Key, req.Manifest
	if req.Operation == "start" && req.Transfer != nil {
		key, manifest = req.Transfer.Key, &req.Transfer.checkTransferManifest
	}
	if req.Fence == nil || n.Authority == nil {
		return out, contract.Error(ports.ErrLeaseLost, &key.Task)
	}
	request := func(m *checkTransferManifest) checkSiteRequest {
		q := checkSiteRequest{Fence: *req.Fence, Key: key, Manifest: m}
		if m != nil {
			q.Repo = n.Repositories[m.Repo]
		}
		return q
	}
	verifyRequest := func(m *checkTransferManifest) error {
		q := request(m)
		var err error
		if proxy, ok := n.Authority.(*NodeProxyClient); ok {
			err = proxy.verifyHostCheck(ctx, n.Binding, q)
		} else {
			err = verifyCheckSite(ctx, n.Authority, n.Parent, n.Binding, q)
		}
		if errorCode(err) == ports.ErrNotFound {
			return contract.Error(ports.ErrBindingChanged, &key.Task)
		}
		return err
	}
	h := n.HostChecks
	switch req.Operation {
	case "upload":
		if manifest == nil {
			return out, contract.Error(ports.ErrBindingChanged, &key.Task)
		}
		if err := verifyRequest(manifest); err != nil {
			return out, err
		}
		return out, h.receive(ctx, n.Binding, key, req.Upload, func() error {
			if !time.Now().Before(manifest.Lease.ExpiresAt) {
				return contract.Error(ports.ErrExecutionUnknown, &key.Task)
			}
			return verifyRequest(manifest)
		})
	case "poll":
		if err := verifyRequest(nil); err != nil {
			return out, err
		}
		return h.poll(ctx, n.Binding, key, verifyRequest)
	case "start-upload":
		if manifest == nil {
			return out, contract.Error(ports.ErrBindingChanged, &key.Task)
		}
		if err := verifyRequest(manifest); err != nil {
			return out, err
		}
		var err error
		req.Transfer, err = h.uploaded(ctx, n.Binding, *manifest, req.Upload)
		if err != nil {
			return out, err
		}
	}
	if req.Transfer == nil {
		return out, invalidBundle()
	}
	if err := verifyRequest(&req.Transfer.checkTransferManifest); err != nil {
		return out, err
	}
	if err := req.Transfer.validate(n.Binding); err != nil {
		return out, err
	}
	return out, h.start(ctx, n.Repositories, n.Binding, req.Transfer, func() error {
		if !time.Now().Before(req.Transfer.Lease.ExpiresAt) {
			return contract.Error(ports.ErrExecutionUnknown, &key.Task)
		}
		return verifyRequest(&req.Transfer.checkTransferManifest)
	}, func(ctx context.Context, release func(context.Context) error) error {
		q := request(&req.Transfer.checkTransferManifest)
		authorized := false
		launch := func(ctx context.Context) error {
			authorized = true
			return release(ctx)
		}
		for {
			var err error
			if proxy, ok := n.Authority.(*NodeProxyClient); ok {
				err = proxy.withHostCheckDispatch(ctx, n.Binding, q, launch)
			} else {
				err = withCheckSiteDispatch(ctx, n.Authority, n.Binding, q, launch)
			}
			if authorized {
				return err
			}
			switch errorCode(err) {
			case ports.ErrClusterUnavailable, ports.ErrNodeTimeout, ports.ErrBusy:
				timer := time.NewTimer(250 * time.Millisecond)
				select {
				case <-ctx.Done():
					timer.Stop()
					return ctx.Err()
				case <-timer.C:
				}
			default:
				if errorCode(err) == ports.ErrNotFound {
					return contract.Error(ports.ErrBindingChanged, &key.Task)
				}
				return err
			}
		}
	})
}

func verifyCheckSite(ctx context.Context, a NodeAuthority, pn *ParentNode, destination ports.NodeBinding, q checkSiteRequest) error {
	return verifyCheckSiteRecords(ctx, a, pn, destination, q, nil)
}

type checkSiteRecords struct {
	task               ports.ClusterTask
	parent             ports.ParentSnapshot
	standaloneRevision ports.Revision
	grant              func(ports.PrincipalID, ports.RepoAlias) (ports.Repository, error)
}

func withCheckSiteDispatch(ctx context.Context, a NodeAuthority, destination ports.NodeBinding, q checkSiteRequest, release func(context.Context) error) error {
	fence, ok := a.(hostCheckDispatchAuthority)
	if !ok {
		return contract.Error(ports.ErrUnsupportedCapability, &q.Key.Task)
	}
	if q.Manifest == nil || q.Key.Site != destination || (q.Fence.Task == nil) == (q.Fence.Member == nil) {
		return contract.Error(ports.ErrBindingChanged, &q.Key.Task)
	}
	return fence.WithHostCheckDispatch(ctx, q.Fence.Task, q.Fence.Member, q.Key.Source, destination,
		func(ctx context.Context, task ports.ClusterTask, parent ports.ParentSnapshot, revision ports.Revision, grant func(ports.PrincipalID, ports.RepoAlias) (ports.Repository, error)) error {
			if err := verifyCheckSiteRecords(ctx, a, nil, destination, q, &checkSiteRecords{task, parent, revision, grant}); err != nil {
				return err
			}
			return release(ctx)
		})
}

func verifyCheckSiteRecords(ctx context.Context, a NodeAuthority, pn *ParentNode, destination ports.NodeBinding, q checkSiteRequest, locked *checkSiteRecords) error {
	k, f := q.Key, q.Fence
	bindingChanged := contract.Error(ports.ErrBindingChanged, &k.Task)
	if k.Site != destination || k.Site.Instance == "" || k.Site.Cluster == "" || k.Site.Cluster != k.Source.Cluster ||
		k.Source.Instance == "" || k.Open <= 0 || k.Lease <= k.Open || !contract.ValidSHA(k.Plan) ||
		!contract.ValidID(string(k.Task), "task") || !contract.ValidID(string(k.Run), "run") {
		return bindingChanged
	}

	var target hostCheckTarget
	var owner ports.PrincipalID
	var pinned ports.Repository
	var claim hostCheckClaim
	var stopped bool
	var inputRevision ports.Revision
	switch {
	case f.Task != nil && f.Member == nil:
		var t ports.ClusterTask
		var err error
		if locked != nil {
			t = locked.task
		} else {
			t, err = a.FenceTask(ctx, *f.Task, &k.Source)
		}
		if err != nil {
			return err
		}
		stopped = t.Desired != "run"
		if t.Task.ID != f.Task.TaskID || t.Placement.LocalTaskID != k.Task || t.Placement.Node != k.Source ||
			t.Spec.Repo.Alias != t.Placement.Repo || t.Snapshot == nil || !stopped && !t.Placement.Reserved {
			return bindingChanged
		}
		var doc struct {
			Run    standaloneCheckRun `json:"host_check_run_binding"`
			Reason ports.ErrorCode    `json:"reason"`
			Claim  hostCheckClaim     `json:"host_check_claim"`
		}
		if jsonv2.Unmarshal(t.Snapshot.Document, &doc) != nil || doc.Reason != ports.ErrHostCheckHandoffPending {
			return bindingChanged
		}
		target = hostCheckTarget{Spec: t.Spec, Task: k.Task, Run: doc.Run.Run,
			Generation: doc.Run.Generation, ControlEpoch: doc.Run.ControlEpoch}
		claim = doc.Claim
		if !stopped && claim.Version != t.Version {
			return bindingChanged
		}
		owner, err = hostCheckOwner(ctx, a, t)
		if err != nil {
			return err
		}
	case f.Member != nil && f.Task == nil:
		control := *f.Member
		if control.ChildName == "" || control.RunID == nil {
			return bindingChanged
		}
		var p ports.ParentSnapshot
		var err error
		if locked != nil {
			p = locked.parent
		} else {
			pa, ok := a.(hostCheckParentAuthority)
			if !ok && pn != nil {
				pa, ok = pn.Authority.(hostCheckParentAuthority)
			}
			if !ok {
				return contract.Error(ports.ErrUnsupportedCapability, &k.Task)
			}
			p, err = pa.FenceHostCheckParent(ctx, control, k.Source)
		}
		if err != nil {
			return err
		}
		stopped = p.Stop
		assigned, err := site(p, control.ChildName, false)
		if err != nil || assigned != k.Source.Node || p.Task.ID != control.ParentID {
			return bindingChanged
		}
		ex, err := parent.Execution(p, control.ChildName, &ports.TaskLease{TaskID: control.ParentID, Owner: control.Owner, Epoch: control.Fence})
		if err != nil {
			return err
		}
		var checkpoint struct {
			Reason ports.ErrorCode `json:"error"`
		}
		if ex.Child.Task.ID != k.Task || ex.Child.State != "blocked" ||
			!stopped && (ex.Control.ControlEpoch != control.ControlEpoch ||
				json.Unmarshal(ex.Child.Document, &checkpoint) != nil || checkpoint.Reason != ports.ErrHostCheckHandoffPending) ||
			ex.Control.Generation != control.Generation || !record.Equal(ex.Control.RunID, control.RunID) ||
			!record.Equal(ex.Control.ManifestSHA, control.ManifestSHA) {
			return bindingChanged
		}
		sourceRepo := p.Definition.NodeRepositories[assigned]
		pinned = p.Definition.NodeRepositories[destination.Node]
		if sourceRepo.Alias == "" || pinned.Alias != sourceRepo.Alias {
			return contract.Error(ports.ErrForbidden, &k.Task)
		}
		ex.Frozen.Repo = sourceRepo
		target = hostCheckTarget{Spec: ex.Frozen, Task: k.Task, Run: *ex.Control.RunID,
			Generation: &ex.Control.Generation, ControlEpoch: &ex.Control.ControlEpoch}
		var doc struct {
			Claims map[string]hostCheckClaim `json:"host_check_claims"`
		}
		if jsonv2.Unmarshal(p.Document, &doc) != nil {
			return bindingChanged
		}
		claim = doc.Claims[control.ChildName]
		owner = p.Task.Owner
		inputRevision = ports.Revision(len(ex.Inputs))
	default:
		return contract.Error(ports.ErrLeaseLost, &k.Task)
	}
	if k.Run != target.Run || claim.Run != k.Run || claim.KeySHA != k.claimDigest() ||
		q.Manifest != nil && !claim.Expires.Equal(q.Manifest.Lease.ExpiresAt) {
		return bindingChanged
	}
	var repo ports.Repository
	var err error
	if locked != nil {
		repo, err = locked.grant(owner, target.Spec.Repo.Alias)
	} else {
		grants, ok := a.(hostCheckSiteAuthority)
		if !ok {
			return contract.Error(ports.ErrUnsupportedCapability, &k.Task)
		}
		repo, err = grants.VerifyHostCheckSite(ctx, k.Source, destination, owner, target.Spec.Repo.Alias)
	}
	if errorCode(err) == ports.ErrNotFound || err == nil && pinned.Alias != "" && pinned != repo {
		return bindingChanged
	}
	if err != nil {
		return err
	}
	if stopped {
		return contract.Error(ports.ErrStopped, &k.Task)
	}
	if !time.Now().Before(claim.Expires) {
		return contract.Error(ports.ErrExecutionUnknown, &k.Task)
	}
	if q.Manifest != nil {
		if q.Manifest.Key != k || q.Repo != repo {
			return bindingChanged
		}
		if err := q.Manifest.matches(target); err != nil {
			return err
		}
		if err := q.Manifest.validate(destination); err != nil {
			return err
		}
		if f.Task != nil && locked != nil {
			inputRevision = locked.standaloneRevision
		} else if f.Task != nil {
			inputs, err := a.ClusterInputs(ctx, f.Task.TaskID)
			if err != nil {
				return err
			}
			inputRevision = ports.Revision(len(inputs))
		}
		if q.Manifest.Plan.InputRevision != inputRevision {
			return contract.Error(ports.ErrInputPending, &k.Task)
		}
	}
	return nil
}
