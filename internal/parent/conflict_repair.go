package parent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/task"
)

const (
	maxRepairRequest = 512 << 10
	repairSeatbelt   = "/usr/bin/sandbox-exec"
)

type localConflictAuthority interface {
	ApplyLocalConflict(context.Context, ports.ParentSnapshot, func() (ports.ParentSnapshot, error)) error
}

type conflictRepair struct {
	git     GitIntegration
	exec    ports.Exec
	inspect ports.ProcessInspector
	worker  func(repo string) string
}

func repairSeatbeltAvailable() bool {
	return runtime.GOOS == "darwin" && repairExecutable(repairSeatbelt)
}

func repairExecutable(path string) bool {
	entry, err := os.Stat(path)
	return err == nil && entry.Mode().IsRegular() && entry.Mode().Perm()&0111 != 0
}

func selectRepairWorker(repo, worktrees string) string {
	path, configured := os.LookupEnv("ATO_CONFLICT_REPAIR_WORKER")
	if !configured {
		return builtinRepair
	}
	if !repairSeatbeltAvailable() || !filepath.IsAbs(path) {
		return ""
	}
	path, err := filepath.EvalSymlinks(path)
	if err != nil || !repairExecutable(path) {
		return ""
	}
	for _, root := range []string{repo, worktrees} {
		real, err := filepath.EvalSymlinks(root)
		if err == nil {
			root = real
		} else if !errors.Is(err, os.ErrNotExist) {
			return ""
		}
		if relative, err := filepath.Rel(root, path); err != nil || filepath.IsLocal(relative) {
			return ""
		}
	}
	return path
}

func newConflictRepair(git *gitops.Repository) *conflictRepair {
	inspect := platform.Inspector{}
	return &conflictRepair{git: GitIntegration{Git: git}, exec: platform.Executor{Inspector: inspect},
		inspect: inspect, worker: func(repo string) string {
			program := selectRepairWorker(repo, git.WorktreesDir)
			if git.LocalStorage != nil && git.LocalStorage.Contains(program) {
				return ""
			}
			return program
		}}
}

func repairError(reason ports.ErrorCode) error {
	return &ports.APIError{Code: reason, Message: "Conflict repair could not settle."}
}

func (c *checkpoint) setRepair(name string, receipt record.ConflictRepair) {
	node := c.nodes[name]
	rows := record.Get[map[string]record.ConflictRepair](node, "conflict_repairs")
	if rows == nil {
		rows = make(map[string]record.ConflictRepair)
	}
	rows[receipt.Key] = receipt
	_ = node.Set("conflict_repairs", rows)
}

func (r *conflictRepair) repairWorktrees(ctx context.Context, ex ports.ChildExecution, key string) (
	authority, proof ports.Worktree, before, incoming ports.GitOID, paths []string, err error,
) {
	m, fields, initial, err := integrationInput(ex)
	if err != nil {
		return
	}
	conflict := record.Get[record.Object](fields, "conflict")
	before, incoming = record.Get[ports.GitOID](conflict, "previous_head"), record.Get[ports.GitOID](conflict, "commit")
	paths = record.Get[[]string](conflict, "paths")
	spec := ex.Frozen
	spec.Base, spec.SharedEnvironmentLinks = before, nil
	id := record.StableTaskID(ex.Parent, "repair/"+key)
	proof, err = r.git.Git.ExpectedWorktree(ports.TaskBinding{ID: id, Repository: spec.Repo}, before)
	if err != nil {
		return
	}
	if !contract.ValidOID(before) || !contract.ValidOID(incoming) ||
		record.Get[ports.SHA256](fields, "parent_spec_sha256") != ex.Authority.Definition.Digest {
		err = repairError("REPAIR_INVALID_EVIDENCE")
		return
	}
	authority, err = r.git.boundIntegration(ctx, ex, initial, fields)
	if err != nil {
		return
	}
	for _, head := range []ports.GitOID{before, incoming} {
		if _, err = localGit(ctx, authority.Path, "merge-base", "--is-ancestor", string(initial), string(head)); err != nil {
			return
		}
	}
	for _, dep := range m.Dependencies {
		if dep.Commit == incoming && dep.ChildName == record.Get[string](conflict, "source") {
			if tree, readErr := localGit(ctx, authority.Path, "rev-parse", string(incoming)+"^{tree}"); readErr == nil && tree == string(dep.Tree) {
				return
			}
		}
	}
	err = repairError("REPAIR_INVALID_EVIDENCE")
	return
}

func (r *conflictRepair) cleanup(ctx context.Context, ex ports.ChildExecution, receipt record.ConflictRepair) error {
	if receipt.PID != 0 {
		if receipt.Birth == "" {
			return repairError(ports.ErrCleanupBlocked)
		}
		group := ports.ProcessGroup{Leader: ports.ProcessIdentity{PID: receipt.PID, Birth: receipt.Birth}, PGID: receipt.PID}
		disposition, err := r.inspect.StopOwnedGroup(ctx, group, time.Second)
		if err != nil || disposition != ports.ProcessExited && disposition != ports.ProcessAbsent && disposition != ports.ProcessOther {
			return repairError(ports.ErrCleanupBlocked)
		}
	}
	_, proof, _, _, _, _ := r.repairWorktrees(ctx, ex, receipt.Key)
	if proof.Base == "" {
		return repairError(ports.ErrCleanupBlocked)
	}
	return r.git.Git.RemoveConflictProof(ctx, proof)
}

func (r *conflictRepair) runCandidate(ctx context.Context, c *checkpoint, ex ports.ChildExecution,
	program string, receipt *record.ConflictRepair, hooks ports.ExecHooks,
) error {
	authority, proof, before, incoming, paths, err := r.repairWorktrees(ctx, ex, receipt.Key)
	if err != nil {
		return err
	}
	spec := ex.Frozen
	rows := make([]ports.DiffFile, 0, len(paths))
	for _, path := range paths {
		rows = append(rows, ports.DiffFile{Path: path, Status: "M"})
	}
	if len(gitops.GuardrailViolations(spec.Guardrails, rows)) != 0 ||
		len(gitops.GuardrailViolations(c.snapshot.Definition.Spec.Guardrails, rows)) != 0 {
		return repairError("REPAIR_GUARDRAILS")
	}
	defs := make([]ports.WorkerContract, 0, len(ex.Manifest.Dependencies))
	for _, dep := range ex.Manifest.Dependencies {
		w := c.definitions[dep.ChildName].Spec.Contract
		if !slices.ContainsFunc(w.Acceptance, func(v ports.Criterion) bool { return v.Kind == ports.CommandCriterion && len(v.Checks) > 0 }) {
			return repairError("REPAIR_CHECKS_REQUIRED")
		}
		defs = append(defs, w)
	}
	spec.Base, spec.SharedEnvironmentLinks = before, nil
	proof, err = r.git.Git.Create(ctx, proof.Task, spec)
	if err != nil {
		return err
	}
	witness, files, err := r.git.Git.ReplayConflict(ctx, proof, authority, before, incoming, paths)
	if err != nil {
		return err
	}
	request, err := json.Marshal(map[string]any{"version": 1, "request_key": receipt.Key, "files": files,
		"objective": spec.Contract.Objective, "scope": spec.Contract.Scope})
	if err != nil || len(request) > maxRepairRequest {
		return repairError("REPAIR_UNSUPPORTED_PATH")
	}
	var candidate map[string]string
	if program == builtinRepair {
		candidate = make(map[string]string, len(files))
		for name, input := range files {
			merged, ok := mergeConflictText(input)
			if !ok {
				return repairError("REPAIR_AMBIGUOUS")
			}
			candidate[name] = merged
		}
		encoded, err := json.Marshal(candidate)
		if err != nil || len(encoded) > maxRepairRequest {
			return repairError("REPAIR_INVALID_CONTENT")
		}
	} else {
		candidate, err = r.propose(ctx, program, request, hooks)
		if err != nil {
			return err
		}
	}
	if stopped, err := hooks.Stop(ctx); err != nil || stopped {
		return repairError("REPAIR_STALE")
	}
	commit, err := r.git.Git.BuildConflictCandidate(ctx, proof, before, incoming, witness, candidate)
	if err != nil {
		return err
	}
	checks, err := r.runChecks(ctx, proof, commit, defs, hooks)
	if err != nil {
		return err
	}
	if stopped, err := hooks.Stop(ctx); err != nil || stopped {
		return repairError("REPAIR_STALE")
	}
	digest, err := witness.Digest()
	if err != nil {
		return err
	}
	if err = r.git.Git.RetainConflictCandidate(ctx, proof, receipt.Key, commit); err != nil {
		return err
	}
	receipt.Commit, receipt.Checks, receipt.Witness = commit, checks, digest
	return nil
}

func (r *conflictRepair) propose(ctx context.Context, program string, request []byte, hooks ports.ExecHooks) (map[string]string, error) {
	runtimeDir, err := os.MkdirTemp("", "ato-conflict-worker-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(runtimeDir)
	runtimeDir, err = filepath.EvalSymlinks(runtimeDir)
	if err != nil {
		return nil, err
	}
	call, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	result, err := r.exec.Run(call, ports.ExecRequest{Role: ports.ProcessWorker, Directory: runtimeDir,
		Argv:  repairSandbox(program, runtimeDir, runtimeDir, false),
		Env:   []string{"PATH=/usr/bin:/bin", "LANG=C", "HOME=" + runtimeDir},
		Stdin: request, NewSession: true, MaxOutputBytes: maxRepairRequest}, hooks)
	if !repairProcessPassed(result) && strings.HasPrefix(string(result.Stderr), "sandbox-exec:") {
		return nil, repairError("REPAIR_WORKER_UNAVAILABLE")
	}
	if err != nil || !repairProcessPassed(result) || result.Truncated {
		return nil, repairError("REPAIR_WORKER_FAILED")
	}
	canonical, err := contract.CanonicalJSON(result.Stdout)
	if err != nil {
		return nil, repairError("REPAIR_INVALID_CONTENT")
	}
	reply, err := record.Decode[record.Object](string(canonical))
	if err != nil {
		return nil, repairError("REPAIR_INVALID_CONTENT")
	}
	if record.Get[string](reply, "status") == "needs_input" && len(reply) == 1 {
		return nil, repairError("REPAIR_AMBIGUOUS")
	}
	proposed, err := record.Decode[map[string]*string](string(reply["files"]))
	if err != nil || len(reply) != 2 || record.Get[string](reply, "status") != "resolved" {
		return nil, repairError("REPAIR_INVALID_CONTENT")
	}
	candidate := make(map[string]string, len(proposed))
	for name, value := range proposed {
		if value == nil {
			return nil, repairError("REPAIR_INVALID_CONTENT")
		}
		candidate[name] = *value
	}
	return candidate, nil
}

func repairProcessPassed(r ports.ProcessResult) bool {
	return r.ExitCode != nil && *r.ExitCode == 0 && (r.Code == "" || r.Code == "OK") &&
		(r.Cleanup == ports.ProcessExited || r.Cleanup == ports.ProcessAbsent)
}

func repairSandbox(program, cwd, scratch string, check bool) []string {
	literal, _ := json.Marshal(program)
	runtimeDir, _ := json.Marshal(scratch)
	profile := "(version 1)(deny default)(allow process-fork)(allow sysctl-read)" +
		"(allow process-exec (literal " + string(literal) + "))" +
		"(allow file-read* (literal " + string(literal) + ") (literal " + string(runtimeDir) +
		`) (subpath "/System/Library") (subpath "/usr/lib") (literal "/dev/null"))`
	if check {
		work, _ := json.Marshal(cwd)
		profile += "(allow file-read* (subpath " + string(work) + ") (subpath " + string(runtimeDir) +
			`) (subpath "/usr/bin") (subpath "/bin"))` +
			"(allow file-write* (subpath " + string(runtimeDir) + `) (literal "/dev/null"))` +
			`(allow process-exec (subpath "/usr/bin") (subpath "/bin"))`
	}
	return []string{repairSeatbelt, "-p", profile, program}
}

func (r *conflictRepair) isolatedCheck(ctx context.Context, dir string, argv []string, hooks ports.ExecHooks) (ports.ProcessResult, error) {
	folder, err := os.MkdirTemp("", "ato-conflict-check-")
	if err != nil {
		return ports.ProcessResult{}, err
	}
	defer os.RemoveAll(folder)
	scratch, err := filepath.EvalSymlinks(folder)
	if err != nil {
		return ports.ProcessResult{}, err
	}
	directory, command := dir, argv
	// This exact grep invocation needs one data file and runs unchanged in a
	// private directory. Other commands must run in the checkout sandbox.
	if len(argv) == 6 && argv[0] == "/usr/bin/grep" && argv[1] == "-Fqx" && argv[2] == "-e" && argv[4] == "--" {
		name := argv[5]
		if name == "-" {
			return ports.ProcessResult{}, repairError("REPAIR_CHECKS_FAILED")
		}
		data, err := gitops.ReadConflictFile(dir, name)
		if err != nil {
			return ports.ProcessResult{}, err
		}
		clone := filepath.Join(scratch, name)
		if err = os.MkdirAll(filepath.Dir(clone), 0700); err != nil {
			return ports.ProcessResult{}, err
		}
		if err = os.WriteFile(clone, data, 0400); err != nil {
			return ports.ProcessResult{}, err
		}
		directory = scratch
	} else {
		command, err = repairCheckCommand(argv, dir, scratch)
		if err != nil {
			return ports.ProcessResult{}, err
		}
	}
	result, err := r.exec.Run(ctx, ports.ExecRequest{Role: ports.ProcessCheck, Directory: directory,
		Argv: command, Env: []string{"PATH=/usr/bin:/bin", "LANG=C", "HOME=" + scratch, "TMPDIR=" + scratch},
		NewSession: true, MaxOutputBytes: 4096}, hooks)
	if !repairProcessPassed(result) && strings.HasPrefix(string(result.Stderr), "sandbox-exec:") {
		return result, repairError("REPAIR_CHECK_SANDBOX_UNAVAILABLE")
	}
	return result, err
}

func repairCheckCommand(argv []string, dir, scratch string) ([]string, error) {
	if !repairSeatbeltAvailable() {
		return nil, repairError("REPAIR_CHECK_SANDBOX_UNAVAILABLE")
	}
	name := argv[0]
	if !filepath.IsAbs(name) && strings.ContainsRune(name, '/') {
		name = filepath.Join(dir, name)
	}
	program, err := exec.LookPath(name)
	if err != nil {
		return nil, err
	}
	program, err = filepath.EvalSymlinks(program)
	if err != nil {
		return nil, err
	}
	return append(repairSandbox(program, dir, scratch, true), argv[1:]...), nil
}

func (r *conflictRepair) runChecks(ctx context.Context, wt ports.Worktree, commit ports.GitOID,
	defs []ports.WorkerContract, hooks ports.ExecHooks) (ports.SHA256, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var receipts [][]string
	for _, w := range defs {
		for _, criterion := range w.Acceptance {
			if criterion.Kind != ports.CommandCriterion {
				continue
			}
			for _, argv := range criterion.Checks {
				stop, err := hooks.Stop(ctx)
				if err != nil || stop {
					return "", repairError("REPAIR_STALE")
				}
				result, err := r.isolatedCheck(ctx, wt.Path, argv, hooks)
				if code(err) == "REPAIR_CHECK_SANDBOX_UNAVAILABLE" {
					return "", err
				}
				if err != nil || !repairProcessPassed(result) || !r.git.Git.ConflictCandidateClean(ctx, wt, commit) {
					return "", repairError("REPAIR_CHECKS_FAILED")
				}
			}
			receipts = append(receipts, []string{w.Objective, criterion.ID})
		}
	}
	raw, err := contract.Encode(receipts)
	return contract.SHA256(raw), err
}

func (e *Engine) driveConflict(ctx context.Context, c *checkpoint, name string, verified map[string]bool) error {
	authority, ok := e.Authority.(localConflictAuthority)
	if e.repair == nil || !ok || c.lease != nil {
		return nil
	}
	ex, err := c.execution(name)
	if err != nil {
		return err
	}
	for _, dep := range c.definitions[name].DependsOn {
		ch := c.child(dep)
		if !verified[dep] || ch.State != "passed" || !matchesDependencyPin(ex.Child.Manifest, ch) {
			return nil
		}
	}
	key := record.ConflictKey(c.snapshot.Task.ID, ex.Child)
	if key == "" {
		// Historical conflicts can lack the Git witness used by automated repair.
		// Keep the checkpoint available for manual resolution.
		return nil
	}
	receipt := record.CurrentConflictRepair(c.snapshot.Task.ID, ex.Child, c.nodes[name])
	allowed := record.RepairAllowed(ex.Parent)
	if receipt.Terminal() && !receipt.CanReopen(ex.Parent) {
		return nil
	}
	// Automated repair has a separate receipt format. It cannot run or
	// reuse a batch covering a dependency's frozen check files.
	protected := slices.ContainsFunc(ex.Manifest.Dependencies, func(dep ports.DependencyProduct) bool {
		return c.definitions[dep.ChildName].Spec.CheckFiles != nil
	})
	auth := task.ConflictRepairAuthorization(c.snapshot.Definition.Spec.Contract, ex.Frozen.Contract)
	if receipt.State == "ready" || receipt.State == "resolved" {
		if protected {
			receipt.State, receipt.Reason = "needs_input", "REPAIR_PROTECTED_CHECKS_UNSUPPORTED"
			c.setRepair(name, receipt)
			return c.save(ctx, e.Authority, false)
		}
		if receipt.State != "ready" || !allowed || auth == "" || receipt.Authorization != auth ||
			receipt.Epoch != c.snapshot.Epoch || receipt.Manifest != ex.Manifest.Digest ||
			receipt.Owner != c.snapshot.Task.Owner || receipt.Spec != c.snapshot.Definition.Digest {
			receipt.State, receipt.Reason = "stale", "REPAIR_STALE"
			c.setRepair(name, receipt)
			return c.save(ctx, e.Authority, false)
		}
	} else {
		// The tick recovers an abandoned running claim before observing inputs.
		if receipt.State == "running" {
			return nil
		}
		previous := receipt
		receipt = record.ConflictRepair{Key: key, Epoch: c.snapshot.Epoch, Manifest: ex.Manifest.Digest,
			Authorization: auth, State: "unavailable", Owner: c.snapshot.Task.Owner, Spec: c.snapshot.Definition.Digest,
			SelectionVersion: 1}
		if previous.Key != "" {
			receipt.Previous = &previous
		}
		program := ""
		switch {
		case !allowed:
			receipt.Reason = "REPAIR_NOT_AUTHORIZED"
		case auth == "":
			receipt.Reason = "REPAIR_AUTHORITY_MISSING"
		case protected:
			receipt.State, receipt.Reason = "needs_input", "REPAIR_PROTECTED_CHECKS_UNSUPPORTED"
		default:
			program = e.repair.worker(ex.Frozen.Repo.Root)
			receipt.Reason = "REPAIR_WORKER_UNAVAILABLE"
		}
		if program != "" {
			receipt.State, receipt.Reason = "running", ""
			receipt.Program = program
			c.status("running", nil)
		}
		c.setRepair(name, receipt)
		if err := c.save(ctx, e.Authority, false); err != nil || program == "" {
			return err
		}
		stop := func(ctx context.Context) (bool, error) {
			fresh, err := e.Authority.Parent(ctx, ex.Parent)
			return err != nil || fresh.Stop || fresh.Epoch != receipt.Epoch || fresh.Task.Owner != receipt.Owner ||
				fresh.Definition.Digest != receipt.Spec, err
		}
		hooks := ports.ExecHooks{Stop: stop, Started: func(g ports.ProcessGroup) error {
			if g.Leader.PID <= 0 || g.Leader.Birth == "" {
				return repairError("REPAIR_DELIVERY_UNKNOWN")
			}
			receipt.PID, receipt.Birth = g.Leader.PID, g.Leader.Birth
			c.setRepair(name, receipt)
			return c.save(ctx, e.Authority, false)
		}}
		err := e.repair.runCandidate(ctx, c, ex, program, &receipt, hooks)
		if stopped, _ := stop(ctx); stopped {
			return nil
		}
		if cleanErr := e.repair.cleanup(ctx, ex, receipt); cleanErr != nil {
			return cleanErr
		}
		if err != nil {
			receipt.State, receipt.Reason = "failed", code(err)
			if !strings.HasPrefix(string(receipt.Reason), "REPAIR_") {
				receipt.Reason = "REPAIR_INVALID_EVIDENCE"
			}
			switch receipt.Reason {
			case "REPAIR_AMBIGUOUS", "REPAIR_CHECKS_REQUIRED":
				receipt.State = "needs_input"
			case "REPAIR_STALE":
				receipt.State = "stale"
			case "REPAIR_WORKER_UNAVAILABLE", "REPAIR_CHECK_SANDBOX_UNAVAILABLE":
				receipt.State = "unavailable"
			}
		} else {
			receipt.State = "ready"
		}
		receipt.PID, receipt.Birth = 0, ""
		c.setRepair(name, receipt)
		if err := c.save(ctx, e.Authority, false); err != nil || receipt.State != "ready" {
			return err
		}
	}
	for _, dep := range c.definitions[name].DependsOn {
		verified, err := e.observe(ctx, c, dep)
		if err != nil || !verified || !matchesDependencyPin(c.child(name).Manifest, c.child(dep)) {
			return err
		}
	}
	if c.child(name).State != "integration_conflict" {
		return nil
	}
	fresh, err := c.execution(name)
	if err != nil {
		return err
	}
	if fresh.Manifest.Digest != receipt.Manifest {
		return repairError(ports.ErrStaleRequest)
	}
	return e.applyConflict(ctx, c, fresh, authority, receipt)
}

func (e *Engine) applyConflict(ctx context.Context, c *checkpoint, ex ports.ChildExecution, authority localConflictAuthority,
	receipt record.ConflictRepair,
) error {
	name := ex.Child.Task.ChildName
	wt, _, before, incoming, _, err := e.repair.repairWorktrees(ctx, ex, receipt.Key)
	if err != nil {
		return err
	}
	var result *checkpoint
	err = authority.ApplyLocalConflict(ctx, c.snapshot, func() (ports.ParentSnapshot, error) {
		if err := e.repair.git.Git.ApplyConflictCandidate(ctx, wt, receipt.Key, receipt.Witness, before, incoming, receipt.Commit); err != nil {
			return ports.ParentSnapshot{}, repairError("REPAIR_STALE")
		}
		next, err := load(c.snapshot, nil)
		if err != nil {
			return ports.ParentSnapshot{}, err
		}
		if err = e.resolveConflict(ctx, next, name, receipt.Commit); err != nil {
			return ports.ParentSnapshot{}, err
		}
		receipt.State, receipt.Reason = "resolved", ""
		next.setRepair(name, receipt)
		_ = next.state.Set("nodes", next.nodes)
		next.snapshot.Document, err = contract.Encode(next.state)
		result = next
		return next.snapshot, err
	})
	if code(err) == "REPAIR_STALE" {
		receipt.State, receipt.Reason = "stale", "REPAIR_STALE"
		c.setRepair(name, receipt)
		return c.save(ctx, e.Authority, false)
	}
	if err != nil {
		return err
	}
	fresh, err := e.checkpoint(ctx, result.snapshot.Task.ID, nil)
	if err == nil {
		*c = *fresh
	}
	return err
}

func (e *Engine) recoverConflict(ctx context.Context, c *checkpoint, name string, stopped bool) (bool, error) {
	if e.repair == nil || c.lease != nil {
		return true, nil
	}
	child := c.child(name)
	receipt := record.CurrentConflictRepair(c.snapshot.Task.ID, child, c.nodes[name])
	if receipt.State != "running" {
		return true, nil
	}
	ex, err := c.execution(name)
	if err != nil {
		return false, err
	}
	if err = e.repair.cleanup(ctx, ex, receipt); err != nil {
		receipt.Reason = record.RepairCleanupUnknown
		c.setRepair(name, receipt)
		return false, c.save(ctx, e.Authority, false)
	}
	receipt.State, receipt.Reason, receipt.PID, receipt.Birth = "unknown", "REPAIR_DELIVERY_UNKNOWN", 0, ""
	if stopped {
		receipt.State, receipt.Reason = "stale", "STOPPED"
	}
	c.setRepair(name, receipt)
	return true, c.save(ctx, e.Authority, false)
}
