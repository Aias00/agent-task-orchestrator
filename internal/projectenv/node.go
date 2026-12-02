// Package projectenv owns the local project checkout and preview effects.
package projectenv

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"mime"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"golang.org/x/sys/unix"
)

// Declaration is installed by the node operator. API callers select its name.
type Declaration struct {
	Name       string          `json:"name"`
	Repository ports.RepoAlias `json:"repo"`
	Argv       []string        `json:"argv"`
	Output     string          `json:"output"`
	TTLSeconds int             `json:"ttl_seconds"`
}

type Node struct {
	ID           ports.NodeID
	Root         string
	Declarations []Declaration
	TeardownOnly bool
	sandbox      ports.Sandbox
	previewDone  func(error)
}

// WithPreviewSandbox runs the supervisor in process with the supplied sandbox.
// Isolated fixtures use it to exercise the same checkout, process-group and
// journal paths on hosts that cannot start a nested native sandbox.
func (n Node) WithPreviewSandbox(sandbox ports.Sandbox, done func(error)) Node {
	n.sandbox, n.previewDone = sandbox, done
	return n
}

var _ ports.LocalProjectResourceNode = Node{}

func digest(v any) (ports.SHA256, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return contract.Digest(b)
}

func problem(code ports.ErrorCode) error { return contract.Error(code, nil) }

func (n Node) Authorize(node ports.NodeID, task ports.TaskBinding) error {
	if node != n.ID || node == "" {
		return problem(ports.ErrForbidden)
	}
	// A node with a frozen remote placement needs its own authenticated
	// execution adapter. The local runner never impersonates that placement.
	if task.Node != nil {
		return problem(ports.ErrUnsupportedCapability)
	}
	return nil
}

func (d Declaration) Validate() error {
	if !contract.ValidAlias(d.Name) || !contract.ValidAlias(string(d.Repository)) ||
		len(d.Argv) == 0 || len(d.Argv) > 64 || !filepath.IsAbs(d.Argv[0]) ||
		d.TTLSeconds < 1 || d.TTLSeconds > 3600 || !filepath.IsLocal(d.Output) || d.Output != filepath.Clean(d.Output) ||
		d.Output == "." || strings.ContainsAny(d.Output, "\\\x00") || !gitops.ProjectPreviewPath(d.Output) {
		return problem(ports.ErrInvalidServerConfig)
	}
	for _, arg := range d.Argv {
		if len(arg) > 4096 || strings.ContainsRune(arg, 0) {
			return problem(ports.ErrInvalidServerConfig)
		}
	}
	return nil
}

func (n Node) declaration(repo ports.RepoAlias, name string) (Declaration, error) {
	var found *Declaration
	for _, d := range n.Declarations {
		if d.Name == name && d.Repository == repo {
			if found != nil || d.Validate() != nil {
				return Declaration{}, problem(ports.ErrInvalidServerConfig)
			}
			found = &d
		}
	}
	if found == nil {
		return Declaration{}, problem(ports.ErrNotFound)
	}
	return *found, nil
}

func (n Node) Declaration(node ports.NodeID, repo ports.RepoAlias, name string) (ports.SHA256, error) {
	if n.TeardownOnly && name != "" {
		return "", problem(ports.ErrUnsupportedCapability)
	}
	if node == "" || node != n.ID {
		return "", problem(ports.ErrForbidden)
	}
	if name == "" {
		return "", nil
	}
	d, err := n.declaration(repo, name)
	if err != nil {
		return "", err
	}
	return digest(d)
}

func (n Node) Capture(ctx context.Context, repo ports.Repository, paths []string) (ports.ResourceSnapshot, error) {
	return gitops.CaptureProjectSnapshot(ctx, repo, paths)
}

type environmentReceipt struct {
	Action ports.ResourceAction
	Launch ports.RequestKey
	Result *ports.ResourceEnvironment
}

type environmentRecord struct {
	Launches        map[ports.RequestKey]environmentReceipt `json:",omitempty"`
	Teardowns       map[ports.RequestKey]environmentReceipt `json:",omitempty"`
	PendingTeardown ports.RequestKey                        `json:",omitempty"`
	View            ports.ResourceEnvironment
	Resource        ports.StoredProjectResource
	Launch          ports.RequestKey
	Supervisor      *ports.ProcessIdentity
	Group           *ports.ProcessGroup
	Output          string
}

type checkout struct {
	dir    string
	git    *gitops.Repository
	tree   ports.Worktree
	target ports.ResourceTarget
}

func taskID(target ports.ResourceTarget) ports.TaskID {
	if target.Task.ChildTaskID != nil {
		return *target.Task.ChildTaskID
	}
	return target.Task.TaskID
}

func deriveCheckoutID(target ports.ResourceTarget) ports.TaskID {
	h := sha256.Sum256([]byte(string(target.Resource) + "/" + string(taskID(target))))
	return ports.TaskID("task-" + hex.EncodeToString(h[:16]))
}

func (n Node) recordDir(resource ports.ProjectResourceID, task ports.TaskID) string {
	return filepath.Join(n.Root, "environments", string(resource), string(task))
}

func (n Node) checkout(target ports.ResourceTarget, resource ports.StoredProjectResource) (checkout, error) {
	if target.Node != n.ID || target.Node == "" || target.Resource != resource.Summary.ID || target.Project != resource.Summary.Project ||
		!contract.ValidID(string(taskID(target)), "task") || !contract.ValidID(string(target.Resource), "resource") ||
		!contract.ValidOID(resource.Summary.Base) || !filepath.IsAbs(n.Root) || filepath.Clean(n.Root) != n.Root {
		return checkout{}, problem(ports.ErrBindingChanged)
	}
	id := deriveCheckoutID(target)
	root := filepath.Join(n.Root, "worktrees")
	return checkout{
		dir: n.recordDir(target.Resource, taskID(target)), git: &gitops.Repository{WorktreesDir: root}, target: target,
		tree: ports.Worktree{Path: filepath.Join(root, string(id)), Ref: "ato/" + string(id), Base: resource.Summary.Base,
			Task: ports.TaskBinding{ID: id, Kind: ports.StandaloneTask, Repository: resource.Repo}},
	}, nil
}

func privateDir(path string) error {
	if err := os.MkdirAll(path, 0700); err != nil {
		return err
	}
	real, err := filepath.EvalSymlinks(path)
	var st unix.Stat_t
	if err != nil || real != path || unix.Lstat(path, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFDIR ||
		st.Mode&0077 != 0 || int(st.Uid) != os.Geteuid() {
		return problem(ports.ErrBindingChanged)
	}
	return nil
}

func (c checkout) lock(ctx context.Context) (ports.FileLease, error) {
	if err := privateDir(c.dir); err != nil {
		return nil, err
	}
	return (platform.Locks{}).Acquire(ctx, filepath.Join(c.dir, "lock"), true)
}

func (c checkout) read(resource ports.StoredProjectResource) (environmentRecord, error) {
	out, err := loadRecord(c.dir)
	if errors.Is(err, os.ErrNotExist) {
		return environmentRecord{View: ports.ResourceEnvironment{
			Resource: c.target.Resource, Task: taskID(c.target), Node: c.target.Node, State: "absent"}, Resource: resource}, nil
	}
	if err != nil {
		return out, err
	}
	if out.View.Task != taskID(c.target) || out.View.Resource != c.target.Resource || out.View.Node != c.target.Node ||
		!sameResource(out.Resource, resource) {
		return out, problem(ports.ErrBindingChanged)
	}
	return out, nil
}

func sameResource(a, b ports.StoredProjectResource) bool {
	return a.Repo == b.Repo && a.Summary.Project == b.Summary.Project && a.Summary.ID == b.Summary.ID &&
		a.Summary.Base == b.Summary.Base && a.Summary.Digest == b.Summary.Digest && a.Summary.PreviewSHA == b.Summary.PreviewSHA
}

func (c checkout) prepare(ctx context.Context, r *environmentRecord, entries []ports.SnapshotEntry) error {
	switch r.View.State {
	case "ready", "starting", "running", "stopped", "failed", "expired", "recovery_required":
		return c.verify(ctx)
	case "absent", "preparing", "cleaned":
	default:
		return problem(ports.ErrCleanupBlocked)
	}
	r.View.State, r.View.Failure = "preparing", ""
	if err := saveRecord(c.dir, *r); err != nil {
		return err
	}
	// On retry a partially applied checkout can be discarded. The preparing
	// state was persisted before creating it, and no process can access it.
	if err := c.git.RemoveProjectCheckout(ctx, c.tree); err != nil {
		return err
	}
	if _, err := c.git.Create(ctx, c.tree.Task, ports.FrozenSpec{Repo: c.tree.Task.Repository, Base: c.tree.Base}); err != nil {
		return err
	}
	if err := gitops.ApplyProjectSnapshot(c.tree.Path, entries, r.Resource.Summary.Files); err != nil {
		return err
	}
	r.View.State = "ready"
	return saveRecord(c.dir, *r)
}

func (c checkout) verify(ctx context.Context) error {
	wt, err := c.git.Verify(ctx, c.tree)
	if err != nil {
		return err
	}
	if wt.Head == nil || *wt.Head != c.tree.Base {
		return problem(ports.ErrBindingChanged)
	}
	return nil
}

func persistRevocation(directory string) error {
	if err := privateDir(directory); err != nil {
		return err
	}
	marker, err := os.OpenFile(filepath.Join(directory, ".revoked"), os.O_WRONLY|os.O_CREATE|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	if err := errors.Join(marker.Sync(), marker.Close()); err != nil {
		return err
	}
	dir, err := os.Open(directory)
	if err != nil {
		return err
	}
	if err := errors.Join(dir.Sync(), dir.Close()); err != nil {
		return err
	}
	return nil
}

func (c checkout) checkRevocation() error {
	_, err := os.Lstat(filepath.Join(filepath.Dir(c.dir), ".revoked"))
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err == nil:
		return problem(ports.ErrForbidden)
	default:
		return err
	}
}

func (c checkout) reject(r *environmentRecord, key ports.RequestKey, action ports.ResourceAction, code ports.ErrorCode) (ports.ResourceEnvironment, error) {
	view := r.View
	if key != "" {
		if r.Launches == nil {
			r.Launches = make(map[ports.RequestKey]environmentReceipt)
		}
		view.Rejection = code
		r.Launches[key] = environmentReceipt{Action: action, Launch: r.Launch, Result: &view}
		if err := saveRecord(c.dir, *r); err != nil {
			return r.View, err
		}
	}
	return view, problem(code)
}

// EnvironmentReceipt reads the keyed node result without preparing a checkout
// or continuing an interrupted operation.
func (n Node) EnvironmentReceipt(ctx context.Context, target ports.ResourceTarget, resource ports.StoredProjectResource,
	action ports.ResourceAction, key ports.RequestKey) (*ports.ResourceEnvironment, error) {
	if !contract.ValidRequestKey(string(key)) {
		return nil, problem(ports.ErrUsage)
	}
	c, err := n.checkout(target, resource)
	if err != nil {
		return nil, err
	}
	if _, err := os.Lstat(c.dir); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	lease, err := c.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer lease.Release()
	r, err := c.read(resource)
	if err != nil {
		return nil, err
	}
	if prior, ok := r.Teardowns[key]; ok {
		if prior.Action != action {
			return nil, problem(ports.ErrRequestConflict)
		}
		return prior.Result, nil
	}
	return previousLaunch(r, action, key)
}

func previousLaunch(r environmentRecord, action ports.ResourceAction, key ports.RequestKey) (*ports.ResourceEnvironment, error) {
	prior, ok := r.Launches[key]
	if !ok {
		if r.Launch != key {
			return nil, nil
		}
		prior = environmentReceipt{Action: ports.ResourceStart, Result: &r.View}
	}
	if prior.Action != action {
		return nil, problem(ports.ErrRequestConflict)
	}
	if prior.Result == nil {
		return nil, problem(ports.ErrStateCorrupt)
	}
	view := *prior.Result
	if view.Rejection == "" && view.Failure == ports.ErrLaunchFailed && action == ports.ResourceStart {
		view.Rejection = ports.ErrLaunchFailed
	}
	return &view, nil
}

func (n Node) Environment(ctx context.Context, target ports.ResourceTarget, resource ports.StoredProjectResource,
	entries []ports.SnapshotEntry, action ports.ResourceAction, key ports.RequestKey) (ports.ResourceEnvironment, error) {
	c, err := n.checkout(target, resource)
	if err != nil {
		return ports.ResourceEnvironment{}, err
	}
	teardown := action == ports.ResourceStop || action == ports.ResourceCleanup
	if teardown && resource.Summary.Revoked {
		if err := persistRevocation(filepath.Dir(c.dir)); err != nil {
			return ports.ResourceEnvironment{}, err
		}
	}
	if action == ports.ResourceStatus || key == "" && teardown {
		if _, err := os.Lstat(c.dir); errors.Is(err, os.ErrNotExist) {
			return ports.ResourceEnvironment{Resource: target.Resource, Task: taskID(target), Node: target.Node, State: "absent"}, nil
		}
	}
	lease, err := c.lock(ctx)
	if err != nil {
		return ports.ResourceEnvironment{}, err
	}
	defer lease.Release()
	r, err := c.read(resource)
	if err != nil {
		return r.View, err
	}
	if key != "" {
		if prior, err := previousLaunch(r, action, key); err != nil {
			return r.View, err
		} else if prior != nil {
			if prior.Rejection != "" {
				return *prior, problem(prior.Rejection)
			}
			return *prior, nil
		}
		if prior, ok := r.Teardowns[key]; ok {
			if prior.Action != action {
				return r.View, problem(ports.ErrRequestConflict)
			}
			if prior.Result != nil {
				return *prior.Result, nil
			}
			if r.PendingTeardown == "" || prior.Launch != r.Launch {
				return r.View, problem(ports.ErrBindingChanged)
			}
		}
	}
	if action == ports.ResourcePrepare || action == ports.ResourceStart {
		if n.TeardownOnly {
			return c.reject(&r, key, action, ports.ErrUnsupportedCapability)
		}
		if resource.Summary.Revoked {
			return c.reject(&r, key, action, ports.ErrForbidden)
		}
		if err := c.checkRevocation(); err != nil {
			if record.Is(err, ports.ErrForbidden) {
				return c.reject(&r, key, action, ports.ErrForbidden)
			}
			return r.View, err
		}
	}
	priorKey := r.PendingTeardown
	canFinish := action == ports.ResourceCleanup || action == ports.ResourceStop && r.Teardowns[priorKey].Action == ports.ResourceStop
	if priorKey != "" && action != ports.ResourceStatus && !canFinish {
		return c.reject(&r, key, action, ports.ErrCleanupBlocked)
	}
	switch action {
	case ports.ResourceStatus:
		r.View, err = observed(ctx, r)
	case ports.ResourcePrepare:
		if err := c.prepare(ctx, &r, entries); err != nil {
			return r.View, err
		}
		r.rememberLaunch(key, action)
		err = saveRecord(c.dir, r)
	case ports.ResourceStart:
		if resource.Summary.Preview == "" {
			return c.reject(&r, key, action, ports.ErrUnsupportedCapability)
		}
		decl, err := n.declaration(resource.Repo.Alias, resource.Summary.Preview)
		if err != nil {
			var denial *ports.APIError
			if errors.As(err, &denial) {
				return c.reject(&r, key, action, denial.Code)
			}
			return r.View, err
		}
		hash, err := digest(decl)
		if err != nil || hash != resource.Summary.PreviewSHA {
			return c.reject(&r, key, action, ports.ErrBindingChanged)
		}
		if r.View.State == "starting" || r.View.State == "running" || r.View.State == "stopping" ||
			r.Group != nil || r.Supervisor != nil {
			return c.reject(&r, key, action, ports.ErrBusy)
		}
		// Older journals only retained the most recent launch view.
		if r.Launch != "" && r.Launches[r.Launch].Result == nil {
			r.rememberLaunch(r.Launch, ports.ResourceStart)
		}
		if err := c.prepare(ctx, &r, entries); err != nil {
			return r.View, err
		}
		err = n.start(ctx, c, &r, decl, key)
		if record.Is(err, ports.ErrLaunchFailed) {
			view := r.View
			view.Rejection = ports.ErrLaunchFailed
			return view, err
		}
		return r.View, err
	case ports.ResourceStop, ports.ResourceCleanup:
		if key != "" && r.PendingTeardown != key {
			if r.Teardowns == nil {
				r.Teardowns = make(map[ports.RequestKey]environmentReceipt)
			}
			r.Teardowns[key] = environmentReceipt{Action: action, Launch: r.Launch}
			r.PendingTeardown = key
			if err := saveRecord(c.dir, r); err != nil {
				return r.View, err
			}
		}
		if r.View.State != "absent" && r.View.State != "cleaned" {
			if r.View.State != "preparing" && r.View.State != "cleaning" {
				if err := c.stop(ctx, &r); err != nil {
					return r.View, err
				}
			}
			if action == ports.ResourceCleanup {
				r.View.State = "cleaning"
				if err := saveRecord(c.dir, r); err != nil {
					return r.View, err
				}
				if err := c.git.RemoveProjectCheckout(ctx, c.tree); err != nil {
					return r.View, err
				}
				if err := os.RemoveAll(filepath.Join(c.dir, "run")); err != nil {
					return r.View, err
				}
				r.View.State = "cleaned"
			}
		}
		for request, receipt := range r.Teardowns {
			if receipt.Result == nil && receipt.Launch == r.Launch {
				final := r.View
				receipt.Result = &final
				r.Teardowns[request] = receipt
			}
		}
		r.PendingTeardown = ""
		err = saveRecord(c.dir, r)
	default:
		err = problem(ports.ErrUsage)
	}
	return r.View, err
}

func (n Node) Content(ctx context.Context, target ports.ResourceTarget, resource ports.StoredProjectResource, name string) (ports.PreviewContent, error) {
	if n.TeardownOnly {
		return ports.PreviewContent{}, problem(ports.ErrUnsupportedCapability)
	}
	if resource.Summary.Revoked {
		return ports.PreviewContent{}, problem(ports.ErrForbidden)
	}
	c, err := n.checkout(target, resource)
	if err != nil {
		return ports.PreviewContent{}, err
	}
	if _, err := os.Lstat(c.dir); errors.Is(err, os.ErrNotExist) {
		return ports.PreviewContent{}, problem(ports.ErrNotFound)
	}
	lease, err := c.lock(ctx)
	if err != nil {
		return ports.PreviewContent{}, err
	}
	defer lease.Release()
	if err := c.checkRevocation(); err != nil {
		return ports.PreviewContent{}, err
	}
	r, err := c.read(resource)
	if err != nil {
		return ports.PreviewContent{}, err
	}
	view, err := observed(ctx, r)
	if err != nil {
		return ports.PreviewContent{}, err
	}
	current, err := n.Declaration(target.Node, resource.Repo.Alias, resource.Summary.Preview)
	if err != nil || current == "" || current != resource.Summary.PreviewSHA || view.State != "running" {
		return ports.PreviewContent{}, problem(ports.ErrNotFound)
	}
	if err := c.verify(ctx); err != nil {
		return ports.PreviewContent{}, err
	}
	if name == "" {
		name = "index.html"
	}
	if !gitops.ProjectPreviewPath(name) || !gitops.ProjectPreviewPath(r.Output) {
		return ports.PreviewContent{}, problem(ports.ErrNotFound)
	}
	data, err := gitops.ReadProjectPreview(filepath.Join(c.dir, "run"), "output/"+r.Output+"/"+name, 2<<20)
	if err != nil {
		return ports.PreviewContent{}, err
	}
	if !time.Now().Before(*view.ExpiresAt) {
		return ports.PreviewContent{}, problem(ports.ErrNotFound)
	}
	contentType := mime.TypeByExtension(filepath.Ext(name))
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	return ports.PreviewContent{ContentType: contentType, Data: data}, nil
}

// CleanupResource reclaims every local environment of an already revoked
// resource. The immutable journal remains available for status and recovery.
func (n Node) CleanupResource(ctx context.Context, resource ports.StoredProjectResource) error {
	id := resource.Summary.ID
	if !resource.Summary.Revoked || !contract.ValidID(string(id), "resource") {
		return problem(ports.ErrBindingChanged)
	}
	directory := n.recordDir(id, "")
	// An older start holds a target lock inside this directory before
	// checking revocation. The scan can therefore clean any start which
	// passed the check before the marker existed.
	if err := persistRevocation(directory); err != nil {
		return err
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		return err
	}
	var failures error
	for _, entry := range entries {
		if entry.Name() == ".revoked" {
			continue
		}
		task := ports.TaskID(entry.Name())
		if !entry.IsDir() || !contract.ValidID(string(task), "task") {
			failures = errors.Join(failures, problem(ports.ErrStateCorrupt))
			continue
		}
		target := ports.ResourceTarget{Project: resource.Summary.Project, Resource: id, Node: n.ID, Task: ports.TaskTarget{TaskID: task}}
		_, err := n.Environment(ctx, target, resource, nil, ports.ResourceCleanup, "")
		failures = errors.Join(failures, err)
	}
	return failures
}
