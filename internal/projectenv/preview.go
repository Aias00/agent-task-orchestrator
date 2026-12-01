package projectenv

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"golang.org/x/sys/unix"
)

const supervisorArgument = "__ato_internal_project_preview_v1"

type launchPlan struct {
	Node        ports.NodeID
	Target      ports.ResourceTarget
	Launch      ports.RequestKey
	Declaration Declaration
}

// Run the supervisor before normal host bootstrapping. It accepts the private
// journal path and a pipe from the initiating process, never public request args.
func init() {
	if len(os.Args) != 3 || os.Args[1] != supervisorArgument {
		return
	}
	input := os.NewFile(0, "preview launch")
	decoder := json.NewDecoder(io.LimitReader(input, 512<<10))
	var plan launchPlan
	if decoder.Decode(&plan) != nil || !filepath.IsAbs(os.Args[2]) {
		os.Exit(2)
	}
	_ = input.Close()
	node := Node{Root: os.Args[2], ID: plan.Node}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	if node.runPreview(ctx, plan) != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

func loadRecord(dir string) (out environmentRecord, err error) {
	path := filepath.Join(dir, "environment.json")
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return out, err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	var stat unix.Stat_t
	if unix.Fstat(fd, &stat) != nil || stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Nlink != 1 ||
		stat.Mode&0077 != 0 || int(stat.Uid) != os.Geteuid() {
		return out, problem(ports.ErrStateCorrupt)
	}
	if err := json.NewDecoder(f).Decode(&out); err != nil {
		return out, problem(ports.ErrStateCorrupt)
	}
	return out, nil
}

func saveRecord(dir string, r environmentRecord) (err error) {
	f, err := os.CreateTemp(dir, ".environment-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if err := json.NewEncoder(f).Encode(r); err != nil {
		return err
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), filepath.Join(dir, "environment.json")); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func observed(ctx context.Context, r environmentRecord) (ports.ResourceEnvironment, error) {
	view := r.View
	if view.State != "starting" && view.State != "running" {
		return view, nil
	}
	if view.ExpiresAt == nil {
		return view, problem(ports.ErrStateCorrupt)
	}
	if !time.Now().Before(*view.ExpiresAt) {
		view.State = "expired"
		return view, nil
	}
	if r.Supervisor == nil {
		view.State = "recovery_required"
		view.Failure = ports.ErrCleanupBlocked
		return view, nil
	}
	identities := []ports.ProcessIdentity{*r.Supervisor}
	if r.Group != nil {
		identities = append(identities, r.Group.Leader)
	}
	for _, identity := range identities {
		inspection, err := (platform.Inspector{}).Inspect(ctx, identity)
		if err != nil {
			return view, err
		}
		if inspection.Disposition != ports.ProcessLive {
			view.State, view.Failure = "recovery_required", ports.ErrCleanupBlocked
			break
		}
	}
	return view, nil
}

func (c checkout) stop(ctx context.Context, r *environmentRecord) error {
	r.View.State = "stopping"
	r.View.ExpiresAt = nil
	// Invalidate access before attempting cleanup. A failed kill retains the
	// original process identity so subsequent cleanup can safely retry.
	if err := saveRecord(c.dir, *r); err != nil {
		return err
	}
	if r.Group != nil {
		state, err := (platform.Inspector{}).StopOwnedGroup(ctx, *r.Group, 0)
		if err != nil || state != ports.ProcessExited {
			return problem(ports.ErrCleanupBlocked)
		}
	} else if r.Supervisor != nil && r.Supervisor.PID != os.Getpid() {
		inspection, err := (platform.Inspector{}).Inspect(ctx, *r.Supervisor)
		if err != nil {
			return problem(ports.ErrCleanupBlocked)
		}
		if inspection.Disposition == ports.ProcessLive {
			state, err := (platform.Inspector{}).StopOwnedGroup(ctx, ports.ProcessGroup{Leader: *r.Supervisor, PGID: r.Supervisor.PID}, 0)
			if err != nil || state != ports.ProcessExited {
				return problem(ports.ErrCleanupBlocked)
			}
		}
	}
	if err := os.RemoveAll(filepath.Join(c.dir, "run")); err != nil {
		return err
	}
	r.Group, r.Supervisor = nil, nil
	r.Output, r.View.State, r.View.Failure = "", "stopped", ""
	return saveRecord(c.dir, *r)
}

func (r *environmentRecord) rememberLaunch(key ports.RequestKey, action ports.ResourceAction) {
	if key == "" {
		return
	}
	if r.Launches == nil {
		r.Launches = make(map[ports.RequestKey]environmentReceipt)
	}
	result := r.View
	r.Launches[key] = environmentReceipt{Action: action, Launch: r.Launch, Result: &result}
}

func (n Node) start(ctx context.Context, c checkout, r *environmentRecord, d Declaration, key ports.RequestKey) error {
	run := filepath.Join(c.dir, "run")
	if err := os.RemoveAll(run); err != nil {
		return err
	}
	if err := privateDir(run); err != nil {
		return err
	}
	expires := time.Now().UTC().Add(time.Duration(d.TTLSeconds) * time.Second)
	r.Launch, r.Output = key, d.Output
	r.View.State, r.View.ExpiresAt, r.View.Failure = "starting", &expires, ""
	r.rememberLaunch(key, ports.ResourceStart)
	if err := saveRecord(c.dir, *r); err != nil {
		return err
	}
	plan := launchPlan{Node: n.ID, Target: c.target, Launch: key, Declaration: d}
	id, err := n.spawnPreview(ctx, plan)
	if err != nil {
		r.View.State, r.View.ExpiresAt, r.View.Failure = "failed", nil, ports.ErrLaunchFailed
		r.rememberLaunch(key, ports.ResourceStart)
		if saveErr := saveRecord(c.dir, *r); saveErr != nil {
			return errors.Join(err, saveErr)
		}
		return problem(ports.ErrLaunchFailed)
	}
	r.Supervisor = &id
	return saveRecord(c.dir, *r)
}

func (n Node) spawnPreview(ctx context.Context, plan launchPlan) (ports.ProcessIdentity, error) {
	if n.sandbox == nil {
		return spawnSupervisor(ctx, n.Root, plan)
	}
	id, err := (platform.Inspector{}).Identify(ctx, os.Getpid())
	if err != nil {
		return id, err
	}
	go func() {
		err := n.runPreview(context.Background(), plan)
		if n.previewDone != nil {
			n.previewDone(err)
		}
	}()
	return id, nil
}

func spawnSupervisor(ctx context.Context, root string, plan launchPlan) (ports.ProcessIdentity, error) {
	self, err := os.Executable()
	if err != nil {
		return ports.ProcessIdentity{}, err
	}
	input, writer, err := os.Pipe()
	if err != nil {
		return ports.ProcessIdentity{}, err
	}
	defer input.Close()
	defer writer.Close()
	cmd := exec.Command(self, supervisorArgument, root)
	cmd.Stdin, cmd.Env = input, []string{"PATH=/usr/bin:/bin", "LC_ALL=C"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err = cmd.Start(); err != nil {
		return ports.ProcessIdentity{}, err
	}
	_ = input.Close()
	// Identify while the child has no launch plan. A crash closes the pipe
	// and a missing or mismatched journal prevents the command from starting.
	id, err := (platform.Inspector{}).Identify(ctx, cmd.Process.Pid)
	if err == nil {
		err = json.NewEncoder(writer).Encode(plan)
	}
	_ = writer.Close()
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return ports.ProcessIdentity{}, err
	}
	go func() { _ = cmd.Wait() }()
	return id, nil
}

func (n Node) runPreview(ctx context.Context, plan launchPlan) error {
	id, err := (platform.Inspector{}).Identify(ctx, os.Getpid())
	if err != nil {
		return err
	}
	// Derive the journal location without a repository lookup. Only fields
	// verified under the environment lease are used for execution.
	if !contract.ValidID(string(plan.Target.Resource), "resource") || !contract.ValidID(string(taskID(plan.Target)), "task") {
		return problem(ports.ErrBindingChanged)
	}
	dir := n.recordDir(plan.Target.Resource, taskID(plan.Target))
	lease, err := (platform.Locks{}).Acquire(ctx, filepath.Join(dir, "lock"), true)
	if err != nil {
		return err
	}
	r, err := loadRecord(dir)
	if err != nil {
		lease.Release()
		return err
	}
	c, err := n.checkout(plan.Target, r.Resource)
	hash, digestErr := digest(plan.Declaration)
	applicable := err == nil && digestErr == nil && c.dir == dir && plan.Declaration.Validate() == nil &&
		hash == r.Resource.Summary.PreviewSHA && r.View.State == "starting" && r.Supervisor != nil &&
		*r.Supervisor == id && r.Launch == plan.Launch && r.View.ExpiresAt != nil &&
		contract.ValidRequestKey(string(plan.Launch))
	if !applicable {
		lease.Release()
		return problem(ports.ErrBindingChanged)
	}
	if err := c.checkRevocation(); err != nil {
		lease.Release()
		return err
	}
	deadline := *r.View.ExpiresAt
	run := filepath.Join(dir, "run")
	processCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	executor := platform.Executor{}
	prepared, execErr := n.preparePreview(processCtx, executor, c, run, plan.Declaration)
	lease.Release()
	var result ports.ProcessResult
	if execErr == nil {
		result, execErr = executor.Run(processCtx, prepared.Exec, ports.ExecHooks{
			Started: func(group ports.ProcessGroup) error {
				return c.recordStarted(processCtx, plan, id, group)
			},
		})
	}
	stillOwned := func(r environmentRecord) bool {
		return r.Launch == plan.Launch && r.Supervisor != nil && *r.Supervisor == id && r.View.State != "stopping"
	}
	// A stop or cleanup persists its claim before signaling the group. The
	// supervisor can exit without waiting for that operation's Git cleanup.
	r, err = loadRecord(dir)
	if err != nil || !stillOwned(r) {
		return err
	}
	cleanup, end := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer end()
	lease, err = c.lock(cleanup)
	if err != nil {
		return err
	}
	defer lease.Release()
	r, err = loadRecord(dir)
	if err != nil || !stillOwned(r) {
		return err
	}
	if r.Group != nil && result.Cleanup != ports.ProcessExited {
		r.View.State, r.View.Failure = "recovery_required", ports.ErrCleanupBlocked
	} else {
		r.Group, r.Supervisor = nil, nil
		switch {
		case !time.Now().Before(deadline):
			r.View.State = "expired"
		case execErr == nil && result.Code == platform.OK:
			r.View.State = "stopped"
		default:
			r.View.State, r.View.Failure = "failed", ports.ErrLaunchFailed
			var api *ports.APIError
			if errors.As(execErr, &api) {
				r.View.Failure = api.Code
			} else if platform.SandboxSetupFailure(result) {
				r.View.Failure = ports.ErrUnsupportedCapability
			}
		}
		r.Output = ""
		if err := os.RemoveAll(run); err != nil {
			return err
		}
	}
	return saveRecord(dir, r)
}

func (n Node) preparePreview(ctx context.Context, executor platform.Executor, c checkout, run string, d Declaration) (ports.SandboxedExec, error) {
	if err := c.verify(ctx); err != nil {
		return ports.SandboxedExec{}, err
	}
	output := filepath.Join(run, "output", d.Output)
	for _, dir := range []string{filepath.Join(run, "tmp"), output} {
		if err := privateDir(dir); err != nil {
			return ports.SandboxedExec{}, err
		}
	}
	sandbox := n.sandbox
	if sandbox == nil {
		sandbox = platform.Sandboxes{Exec: executor, Home: run, ATOState: n.Root, CodexHome: n.Root}
	}
	network := false
	req := ports.SandboxRequest{Role: ports.ProcessPreview, Worktree: c.tree.Path, RuntimeDir: run,
		Policy: ports.SandboxPolicy{Mode: ports.SandboxWorkspaceWrite, NetworkAccess: &network}}
	cmd := ports.ExecRequest{Role: ports.ProcessPreview, Argv: d.Argv, Directory: c.tree.Path,
		Env:            []string{"PATH=/usr/bin:/bin", "LC_ALL=C", "HOME=" + run, "TMPDIR=" + run + "/tmp", "ATO_PREVIEW_OUTPUT=" + output},
		MaxOutputBytes: 4096, NewSession: true}
	report, err := sandbox.Diagnose(ctx, req)
	if err != nil {
		return ports.SandboxedExec{}, err
	}
	if report.Available == nil || !*report.Available {
		return ports.SandboxedExec{}, problem(ports.ErrUnsupportedCapability)
	}
	return sandbox.Prepare(ctx, req, cmd)
}

func (c checkout) recordStarted(ctx context.Context, plan launchPlan, id ports.ProcessIdentity, group ports.ProcessGroup) error {
	lease, err := c.lock(ctx)
	if err != nil {
		return err
	}
	defer lease.Release()
	r, err := loadRecord(c.dir)
	if err != nil {
		return err
	}
	if err := c.checkRevocation(); err != nil {
		return err
	}
	if r.Launch != plan.Launch || r.View.State != "starting" || r.Supervisor == nil || *r.Supervisor != id {
		return problem(ports.ErrStopped)
	}
	r.Group, r.View.State = &group, "running"
	return saveRecord(c.dir, r)
}
