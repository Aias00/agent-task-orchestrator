package runtime

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"golang.org/x/sys/unix"
)

// ExecutorArgument is intercepted by the composition root before CLI parsing.
// The private inherited pipe supplies only launch settings. The child reloads
// the authoritative task and run from storage before claiming either.
const ExecutorArgument = "__ato_internal_executor_v1"

type launchOptions struct {
	Task             ports.TaskID       `json:"task_id"`
	Run              ports.RunID        `json:"run_id"`
	Spec             ports.SHA256       `json:"spec_sha256"`
	Token            ports.SHA256       `json:"launch_intent,omitempty"`
	ChecksOnly       bool               `json:"checks_only"`
	VerificationOnly bool               `json:"verification_only"`
	DAG              *dagLaunch         `json:"dag,omitempty"`
	Node             *ports.NodeBinding `json:"node,omitempty"`
}

type dagLaunch struct {
	Kind         ports.TaskKind    `json:"kind"`
	ParentID     *ports.TaskID     `json:"parent_task_id"`
	ChildName    string            `json:"child_name"`
	Generation   *ports.Generation `json:"generation"`
	ControlEpoch *ports.Epoch      `json:"control_epoch"`
	Owner        ports.PrincipalID `json:"owner"`
	Checkout     *ports.TaskID     `json:"checkout"`
}

func launchPayload(p ports.RunPreparation) ([]byte, error) {
	opt := launchOptions{Task: p.Task.ID, Run: p.RunID, Spec: p.Frozen.Digest, Token: p.LaunchToken,
		ChecksOnly: p.ChecksOnly, VerificationOnly: p.VerificationOnly, Node: p.Task.Node}
	b := p.Task
	if b.Kind == ports.ChildTask || b.Kind == ports.FinalTask {
		if p.Worktree == nil {
			return nil, invalid(ports.ErrBindingChanged)
		}
		opt.DAG = &dagLaunch{Kind: b.Kind, ParentID: b.ParentID, ChildName: b.ChildName, Generation: b.Generation,
			ControlEpoch: b.ControlEpoch, Owner: b.Owner, Checkout: p.Worktree.Task.LocalTaskID}
	}
	return json.Marshal(opt)
}

type Launcher struct {
	Rows            ports.TaskRows
	Runs            ports.LocalRunTx
	EffectAuthority ports.BudgetAuthority
	Inspector       ports.ProcessInspector
	Locks           ports.HostLocks
	RuntimeRoot     string
	Executable      string
	// Explicit host environment for the executor. The composition root strips
	// transport secrets and configures the exact state roots before injecting it.
	Environment []string
}

var _ ports.RunLauncher = (*Launcher)(nil)

func runDirectory(root string, task ports.TaskID, run ports.RunID) (string, error) {
	if !filepath.IsAbs(root) || !contract.ValidID(string(task), "task") || !contract.ValidID(string(run), "run") {
		return "", invalid(ports.ErrInvalidID)
	}
	return filepath.Join(root, string(task), string(run)), nil
}

func privateDirectory(path string) error {
	if err := platform.EnsurePrivateDir(path, true); err != nil {
		if errors.Is(err, platform.ErrPrivateDir) {
			return invalid(ports.ErrInvalidEvidence)
		}
		return err
	}
	actual, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	// The frozen host root may itself use a platform alias (/var on macOS).
	root, err := filepath.EvalSymlinks(filepath.Dir(filepath.Dir(path)))
	if err != nil {
		return err
	}
	expected := filepath.Join(root, filepath.Base(filepath.Dir(path)), filepath.Base(path))
	if actual != expected {
		return invalid(ports.ErrInvalidEvidence)
	}

	return nil
}

func openPrivateLog(path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_WRONLY|unix.O_APPEND|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), path)
	info, err := file.Stat()
	var stat unix.Stat_t
	if err != nil || unix.Fstat(fd, &stat) != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || stat.Nlink != 1 {
		file.Close()
		return nil, invalid(ports.ErrInvalidEvidence)
	}
	return file, nil
}

func (l *Launcher) Launch(ctx context.Context, p ports.RunPreparation) (ports.LaunchReceipt, error) {
	ctx, cancel := short(context.WithoutCancel(ctx))
	defer cancel()
	tx, ok := l.Runs.(ports.RunLaunchTx)
	if !ok || l.Inspector == nil || l.Locks == nil {
		return launchFailure(ports.EffectUnknown, invalid(ports.ErrUnsupportedCapability))
	}
	r, err := l.Rows.Run(ctx, p.RunID)
	if err != nil {
		return launchFailure(ports.EffectUnknown, err)
	}
	if r.Binding.Task.ID != p.Task.ID {
		return launchFailure(ports.EffectUnknown, invalid(ports.ErrBindingChanged))
	}
	if r.State != ports.RunLaunching || r.Stop || r.Executor != nil || r.Launch != nil {
		return l.observeLaunch(ctx, p, r)
	}
	// R1 reservations did not record a database intent. Observe only.
	if r.Preparation == nil {
		return launchFailure(ports.EffectUnknown, nil)
	}
	launcher, err := l.Inspector.Identify(ctx, os.Getpid())
	if err != nil {
		return launchFailure(ports.EffectUnknown, err)
	}
	var nonce [32]byte
	if _, err = rand.Read(nonce[:]); err != nil {
		return launchFailure(ports.EffectUnknown, err)
	}
	p.LaunchToken = contract.SHA256(nonce[:])
	intent := ports.LaunchIntent{Run: r.Binding, Spec: p.Frozen.Digest, Token: p.LaunchToken, Launcher: launcher,
		Request: p.Request, FollowupVersion: p.FollowupVersion}
	if err = tx.ReserveRunLaunch(ctx, intent); err != nil {
		return launchFailure(ports.EffectUnknown, err)
	}
	receipt, err := l.launchReserved(ctx, p, r.Preparation.Admission)
	if receipt.State == ports.EffectApplied {
		return receipt, nil
	}
	settle, cancelSettle := short(context.WithoutCancel(ctx))
	defer cancelSettle()
	saved, settleErr := tx.SettleRunLaunch(settle, ports.LaunchSettlement{Intent: intent, State: receipt.State, Process: receipt.Process})
	if settleErr != nil {
		observed, readErr := l.Rows.Run(settle, p.RunID)
		if readErr == nil && observed.Launch != nil && observed.Launch.Claimed {
			return l.observeLaunch(settle, p, observed)
		}
		return launchFailure(ports.EffectUnknown, errors.Join(err, settleErr))
	}
	return saved, err
}

func (l *Launcher) launchReserved(ctx context.Context, p ports.RunPreparation, admission *ports.BudgetAdmission) (ports.LaunchReceipt, error) {
	path, err := runDirectory(l.RuntimeRoot, p.Task.ID, p.RunID)
	if err != nil {
		return launchFailure(ports.EffectNotIssued, err)
	}
	if err = privateDirectory(path); err != nil {
		return launchFailure(ports.EffectNotIssued, err)
	}
	lease, err := l.Locks.Acquire(ctx, filepath.Join(path, "launch.lock"), true)
	if err != nil {
		return launchFailure(ports.EffectNotIssued, err)
	}
	defer lease.Release()
	if l.Environment == nil || !filepath.IsAbs(l.Executable) {
		return launchFailure(ports.EffectNotIssued, invalid(ports.ErrUnsupportedCapability))
	}
	if err = reserveLaunch(path, p); err != nil {
		state := ports.EffectNotIssued
		if errors.Is(err, os.ErrExist) {
			state = ports.EffectUnknown
		}
		return launchFailure(state, err)
	}
	return l.spawn(ctx, p, path, admission)
}

func (l *Launcher) spawn(ctx context.Context, p ports.RunPreparation, path string, admission *ports.BudgetAdmission) (ports.LaunchReceipt, error) {
	payload, err := launchPayload(p)
	if err != nil {
		return launchFailure(ports.EffectNotIssued, err)
	}
	if len(payload) > 4096 {
		return launchFailure(ports.EffectNotIssued, invalid(ports.ErrInvalidEvidence))
	}
	log, err := openPrivateLog(filepath.Join(path, "runner.log"))
	if err != nil {
		return launchFailure(ports.EffectNotIssued, err)
	}
	defer log.Close()
	read, write, err := os.Pipe()
	if err != nil {
		return launchFailure(ports.EffectNotIssued, err)
	}
	defer read.Close()
	defer write.Close()
	cmd := exec.Command(l.Executable, ExecutorArgument, string(p.Task.ID), string(p.RunID))
	cmd.ExtraFiles = []*os.File{read}
	var broker net.Conn
	if admission != nil && admission.Head.Location.Site.Authority == ports.ClusterAuthority {
		var peer *os.File
		broker, peer, err = budgetSocket()
		if err != nil {
			return launchFailure(ports.EffectNotIssued, err)
		}
		defer peer.Close()
		defer func() {
			if broker != nil {
				broker.Close()
			}
		}()
		cmd.ExtraFiles = append(cmd.ExtraFiles, peer)
	}
	cmd.Stdout, cmd.Stderr = log, log
	cmd.Env = make([]string, 0, len(l.Environment))
	for _, kv := range l.Environment {
		key, _, _ := strings.Cut(kv, "=")
		switch key {
		case "CODEX_THREAD_ID", "ATO_SUBMISSION_KIND", "ANTIGRAVITY_CONVERSATION_ID", "ATO_ACTOR_FILE":
			continue
		}
		cmd.Env = append(cmd.Env, kv)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err = ctx.Err(); err != nil {
		return launchFailure(ports.EffectNotIssued, err)
	}
	if err = cmd.Start(); err != nil {
		return launchFailure(ports.EffectNotIssued, err)
	}
	read.Close()
	// Reap on this host when it remains alive. The new session and file-backed
	// streams allow ordinary parent exit without cancelling or breaking the run.
	defer func() { go func() { _ = cmd.Wait() }() }()
	identity, err := l.Inspector.Identify(ctx, cmd.Process.Pid)
	if err != nil {
		return launchFailure(ports.EffectUnknown, err)
	}
	if err = l.Runs.MarkRunStarted(ctx, ports.RunClaim{TaskID: p.Task.ID, RunID: p.RunID, Identity: identity, LaunchToken: p.LaunchToken}); err != nil {
		return unknownProcess(identity, err)
	}
	if admission != nil {
		if err = l.ConfirmPreparation(ctx, p.Task.ID, p.RunID, identity, admission); err != nil {
			return unknownProcess(identity, err)
		}
	}
	if broker != nil {
		row, e := l.Rows.Run(ctx, p.RunID)
		if e != nil {
			return unknownProcess(identity, e)
		}
		if row.Preparation == nil || row.Preparation.RetryAuthority == nil || row.Preparation.RetryAuthority.Run.Head != admission.Head || row.Preparation.RetryAuthority.Run.Run != p.RunID {
			return unknownProcess(identity, invalid(ports.ErrBindingChanged))
		}
		go l.serveBudget(broker, row.Preparation.RetryAuthority.Run)
		broker = nil
	}
	// EOF without the complete object cannot release the child. No execution
	// starts before MarkRunStarted commits the host-observed PID and birth.
	end, _ := ctx.Deadline()
	if err = write.SetWriteDeadline(end); err != nil {
		return unknownProcess(identity, err)
	}
	n, err := write.Write(payload)
	if err != nil || n != len(payload) {
		return unknownProcess(identity, errors.Join(err, io.ErrShortWrite))
	}
	if err = write.Close(); err != nil {
		return unknownProcess(identity, err)
	}
	return ports.LaunchReceipt{State: ports.EffectApplied, Process: &identity}, nil
}

func launchFailure(state ports.EffectState, err error) (ports.LaunchReceipt, error) {
	code := ports.ErrExecutionUnknown
	if state == ports.EffectNotIssued {
		code = ports.ErrLaunchFailed
	}
	return ports.LaunchReceipt{State: state, Reason: &code}, err
}

func unknownProcess(identity ports.ProcessIdentity, err error) (ports.LaunchReceipt, error) {
	receipt, err := launchFailure(ports.EffectUnknown, err)
	receipt.Process = &identity
	return receipt, err
}

func (l *Launcher) ReconcileLaunch(ctx context.Context, p ports.RunPreparation) (ports.LaunchReceipt, error) {
	ctx, cancel := short(ctx)
	defer cancel()
	r, err := l.Rows.Run(ctx, p.RunID)
	if err != nil {
		return launchFailure(ports.EffectUnknown, err)
	}
	return l.observeLaunch(ctx, p, r)
}

func (l *Launcher) observeLaunch(ctx context.Context, p ports.RunPreparation, r ports.RunRecord) (ports.LaunchReceipt, error) {
	if r.Binding.Task.ID != p.Task.ID || r.Kind != p.Kind {
		return launchFailure(ports.EffectUnknown, invalid(ports.ErrBindingChanged))
	}
	if r.Launch != nil {
		if r.Launch.Receipt.State != "" {
			return r.Launch.Receipt, nil
		}
		if r.Launch.Claimed {
			return ports.LaunchReceipt{State: ports.EffectApplied, Process: r.Executor, Reason: r.Reason}, nil
		}
		if tx, ok := l.Runs.(ports.RunLaunchTx); ok && l.Inspector != nil {
			gone := func(id ports.ProcessIdentity) bool {
				observation, err := l.Inspector.Inspect(ctx, id)
				return err == nil && observation.Identity == id && cleaned(observation.Disposition)
			}
			if gone(r.Launch.Intent.Launcher) || r.Executor != nil && gone(*r.Executor) {
				return tx.SettleRunLaunch(ctx, ports.LaunchSettlement{Intent: r.Launch.Intent, State: ports.EffectUnknown, Process: r.Executor})
			}
		}
	}
	if r.Kind == ports.RunHostGit {
		state := ports.EffectUnknown
		if r.State == ports.RunSettled && r.Outcome != nil {
			if *r.Outcome == "completed" && r.Reason == nil {
				state = ports.EffectApplied
			} else if *r.Outcome == "blocked" && r.Reason != nil && (*r.Reason == ports.ErrHostGitConflict || *r.Reason == ports.ErrHostPushFailed || *r.Reason == ports.ErrLandingRepairRequired) {
				state = ports.EffectRejected
			}
		}
		return ports.LaunchReceipt{State: state, Process: r.Executor, Reason: r.Reason}, nil
	}
	if r.Executor != nil && l.Inspector != nil {
		observation, err := l.Inspector.Inspect(ctx, *r.Executor)
		if err == nil && observation.Disposition == ports.ProcessLive {
			return ports.LaunchReceipt{State: ports.EffectPrepared, Process: r.Executor}, nil
		}
	}
	return launchFailure(ports.EffectUnknown, nil)
}

// ServeExecutor executes the private child entry. Bootstrap supplies the same
// storage, platform, provider and verification ports used for local admission.
func ServeExecutor(ctx context.Context, argv []string, rows ports.TaskRows, executor ports.RunExecutor) (bool, error) {
	if len(argv) == 0 || argv[0] != ExecutorArgument {
		return false, nil
	}
	if len(argv) != 3 {
		return true, invalid(ports.ErrUsage)
	}
	if err := unix.SetNonblock(3, true); err != nil {
		return true, err
	}
	gate := os.NewFile(3, "executor-launch-gate")
	if gate == nil {
		return true, invalid(ports.ErrInvalidEvidence)
	}
	defer gate.Close()
	if err := gate.SetReadDeadline(time.Now().Add(shortCall)); err != nil {
		return true, err
	}
	data, err := io.ReadAll(io.LimitReader(gate, 4097))
	if err != nil {
		return true, err
	}
	var opt launchOptions
	if len(data) > 4096 || json.Unmarshal(data, &opt) != nil || string(opt.Task) != argv[1] || string(opt.Run) != argv[2] ||
		!contract.ValidID(argv[1], "task") || !contract.ValidID(argv[2], "run") || !contract.ValidSHA(opt.Spec) {
		return true, invalid(ports.ErrInvalidEvidence)
	}
	call, cancel := short(ctx)
	task, err := rows.Task(call, opt.Task)
	if err != nil {
		cancel()
		return true, err
	}
	run, err := rows.Run(call, opt.Run)
	cancel()
	if err != nil {
		return true, err
	}
	if (run.Preparation != nil && (run.Preparation.ChecksOnly != opt.ChecksOnly || run.Preparation.VerificationOnly != opt.VerificationOnly)) ||
		task.Spec.Digest != opt.Spec || run.Binding.Task.ID != opt.Task || run.State != ports.RunRunning ||
		(run.Launch != nil && (run.Launch.Intent.Token != opt.Token || run.Launch.Receipt.State != "")) ||
		run.Executor == nil || run.Executor.PID != os.Getpid() || run.Stop {
		return true, invalid(ports.ErrBindingChanged)
	}
	prep := ports.RunPreparation{
		Task: task.Summary.Task, RunID: opt.Run, Kind: run.Kind, Frozen: task.Spec, Worktree: task.Worktree,
		ChecksOnly: opt.ChecksOnly, VerificationOnly: opt.VerificationOnly, LaunchToken: opt.Token,
	}
	prep.Task.Node = opt.Node
	if d := opt.DAG; d != nil {
		if (task.Origin.Kind != "child_task" && task.Origin.Kind != "cluster_workflow") ||
			(d.Kind != ports.ChildTask && d.Kind != ports.FinalTask) || task.Worktree == nil ||
			d.Checkout == nil || !contract.ValidID(string(*d.Checkout), "task") ||
			filepath.Base(task.Worktree.Path) != string(*d.Checkout) ||
			Worktree(*task.Worktree).Ref != "ato/"+string(*d.Checkout) {
			return true, invalid(ports.ErrBindingChanged)
		}
		prep.Task.Kind, prep.Task.ParentID, prep.Task.ChildName = d.Kind, d.ParentID, d.ChildName
		prep.Task.Generation, prep.Task.ControlEpoch, prep.Task.Owner = d.Generation, d.ControlEpoch, d.Owner
		wt := *task.Worktree
		wt.Task, wt.Task.LocalTaskID = prep.Task, d.Checkout
		prep.Worktree = &wt
	}
	if run.Preparation != nil && run.Preparation.Admission != nil && run.Preparation.Admission.Head.Location.Site.Authority == ports.ClusterAuthority {
		engine, ok := executor.(*Executor)
		if !ok || run.Preparation.RetryAuthority == nil || run.Preparation.RetryAuthority.Run.Head != run.Preparation.Admission.Head || run.Preparation.RetryAuthority.Run.Run != opt.Run {
			return true, invalid(ports.ErrBindingChanged)
		}
		conn, e := budgetConn(4)
		if e != nil {
			return true, e
		}
		defer conn.Close()
		engine.EffectAuthority = executorBudgetClient(conn)
	}
	// The private process has its own lifetime. Its context is canceled
	// by the command's shutdown signal, independently of submitting callers.
	return true, executor.Execute(context.WithValue(ctx, executorShutdownKey{}, ctx), prep)
}

func reserveLaunch(path string, p ports.RunPreparation) error {
	payload, err := launchPayload(p)
	if err != nil {
		return err
	}
	file, err := os.OpenFile(filepath.Join(path, "launch.intent"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer file.Close()
	if _, err = file.Write(payload); err != nil {
		return err
	}
	if err = file.Sync(); err != nil {
		return err
	}
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
