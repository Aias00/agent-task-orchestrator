package cluster

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/core/verification"
)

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
	if err := s.ActionPolicy.Require(ports.PolicyHostCheck, &transfer.Key.Task); err != nil {
		return err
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
		Contract: ports.WorkerContract{CommitOnCompletion: t.Commit, PushOnCompletion: t.Push}}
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
		if releaseFence != nil {
			releaseFence()
		}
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
			q.Repo, _ = n.lookupRepository(ctx, m.Repo)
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
	repo, err := n.lookupRepository(ctx, req.Transfer.Repo)
	if err != nil {
		return out, err
	}
	return out, h.start(ctx, map[ports.RepoAlias]ports.Repository{repo.Alias: repo}, n.Binding, req.Transfer, func() error {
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
