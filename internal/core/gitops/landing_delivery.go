package gitops

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"golang.org/x/sys/unix"
)

// The artifact records the exact ref and head observed at push time. Scope
// it to this publication run so a host-only retry has its own receipt.
func pushReceiptName(c ports.GitCandidate) string {
	return sha([]byte(string(c.Run.RunID)+"\x00"+string(c.Commit)+"\x00"+string(c.Product.ID))) + ".push"
}

func (r *Repository) savePushReceipt(c ports.GitCandidate, receipt ports.LandingReceipt) error {
	dir, err := r.artifactDirectory(taskID(c.Run.Task), true)
	if err != nil {
		return err
	}
	data, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	if err = writeAtomic(filepath.Join(dir, pushReceiptName(c)), data); err != nil {
		return err
	}
	return syncCleanupParents(dir, r.ArtifactsDir)
}

func (r *Repository) PushReceipt(c ports.GitCandidate) (*ports.LandingReceipt, error) {
	id := taskID(c.Run.Task)
	if !taskPattern.MatchString(string(id)) || !filepath.IsAbs(r.ArtifactsDir) {
		return nil, failure(ports.ErrInvalidEvidence, "invalid publication artifact binding")
	}
	data, err := readRegular(filepath.Join(r.ArtifactsDir, string(id), pushReceiptName(c)), 8192)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var receipt ports.LandingReceipt
	if json.Unmarshal(data, &receipt) != nil || !contract.ValidLandingBranchRef(receipt.Target) ||
		!oidPattern.MatchString(string(receipt.Head)) ||
		(receipt.Push != "pushed" && receipt.Push != "observed" && receipt.Push != "failed" && receipt.Push != "not_sent" && receipt.Push != "skipped") ||
		receipt.Push == "observed" && receipt.Intent == "" ||
		receipt.NonFastForward && receipt.Push != "failed" ||
		receipt.Intent != "" && !contract.ValidSHA(receipt.Intent) {
		return nil, failure(ports.ErrInvalidEvidence, "invalid publication push receipt")
	}
	return &receipt, nil
}

func (r *Repository) emptyLanding(ctx context.Context, wt ports.Worktree, c ports.GitCandidate) (bool, error) {
	if c.Commit == c.Expected {
		return true, nil
	}
	baseline := c.Product.Base
	plan, err := r.candidateLandingRepair(wt, c)
	if err != nil {
		return false, err
	}
	if plan != nil {
		baseline = plan.Target
	}
	root := wt.Task.Repository.Root
	before, err := gitText(ctx, root, nil, "rev-parse", "--verify", string(baseline)+"^{tree}")
	if err != nil {
		return false, err
	}
	after, err := gitText(ctx, root, nil, "rev-parse", "--verify", string(c.Commit)+"^{tree}")
	return before == after, err
}

// Resolve only the original witness after checkout synchronization. When
// the product made no change, there is no commit to send.
func (r *Repository) landingReceipt(ctx context.Context, wt ports.Worktree, c ports.GitCandidate, manifest *ports.FrozenCheckFiles, mainOnly bool) (ports.LandingReceipt, error) {
	empty, err := r.emptyLanding(ctx, wt, c)
	if err != nil {
		return ports.LandingReceipt{}, err
	}
	if empty {
		return ports.LandingReceipt{Head: c.Commit, Push: "skipped"}, nil
	}
	t, err := r.readLanding(ctx, wt, c, manifest, mainOnly)
	if err != nil {
		return ports.LandingReceipt{}, err
	}
	if !t.landed || !t.witnessed || t.pending != "" || t.ref == "" {
		return ports.LandingReceipt{}, failure(ports.ErrHostGitConflict, "target no longer contains the witnessed landing")
	}
	receipt := ports.LandingReceipt{Target: t.ref, Head: t.witness}
	noOp, err := optionalOID(ctx, wt.Task.Repository.Root, t.noOpRef)
	if err != nil {
		return receipt, err
	}
	if noOp != "" {
		if noOp != t.witness {
			return receipt, failure(ports.ErrInvalidEvidence, "unchanged landing marker differs from the witness")
		}
		receipt.Push = "skipped"
	}
	return receipt, nil
}

func (r *Repository) prepareLandingPush(ctx context.Context, wt ports.Worktree, c ports.GitCandidate, manifest *ports.FrozenCheckFiles, mainOnly bool) (ports.LandingReceipt, *ports.LandingPush, error) {
	receipt, err := r.landingReceipt(ctx, wt, c, manifest, mainOnly)
	if err != nil || receipt.Push == "skipped" {
		return receipt, nil, err
	}
	repo := wt.Task.Repository
	address, protocol, err := remoteDeliveryEndpoint(ctx, repo)
	if err != nil {
		return receipt, nil, failure(ports.ErrHostPushFailed, "origin is unavailable")
	}
	origin := landingOrigin(repo, address, protocol)
	plan, err := r.candidateLandingRepair(wt, c)
	if err != nil {
		return receipt, nil, err
	}
	if plan != nil && plan.Origin != "" && plan.Origin != origin {
		return receipt, nil, failure(ports.ErrBindingChanged, "origin changed after landing verification")
	}
	return receipt, &ports.LandingPush{Target: receipt.Target, Head: receipt.Head, Remote: origin}, nil
}

func sendLanding(ctx context.Context, repo ports.Repository, p ports.LandingPush, held *os.File) (ports.LandingReceipt, error) {
	receipt := ports.LandingReceipt{Target: p.Target, Head: p.Head}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	address, protocol, err := remoteDeliveryEndpoint(ctx, repo)
	if err != nil {
		receipt.Push = "not_sent" // Git was never started.
		return receipt, failure(ports.ErrHostPushFailed, "origin is unavailable")
	}
	if p.Remote != "" && p.Remote != landingOrigin(repo, address, protocol) {
		receipt.Push = "not_sent"
		return receipt, failure(ports.ErrBindingChanged, "origin changed after landing verification")
	}
	root, err := initLandingRemote(ctx, p.Head)
	if err != nil {
		receipt.Push = "not_sent"
		return receipt, err
	}
	defer os.RemoveAll(root)
	env := append(deliveryEnvironment(protocol), "GIT_ALTERNATE_OBJECT_DIRECTORIES="+strconv.Quote(filepath.Join(string(repo.Key), "objects")))
	if _, err = git(ctx, root, env, nil, "update-ref", p.Target, string(p.Head)); err != nil {
		receipt.Push = "not_sent"
		return receipt, err
	}
	args := append([]string{"-c", "remote.origin.url=" + address, "-c", "http.followRedirects=false"}, hostDeliverySettings(address, protocol)...)
	cmd := gitCommand(ctx, root, env, append(args, "push", "--porcelain", "origin", p.Target+":"+p.Target)...)
	if held != nil {
		cmd.ExtraFiles = []*os.File{held}
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if err := unix.Kill(-cmd.Process.Pid, unix.SIGKILL); !errors.Is(err, unix.ESRCH) {
			return err
		}
		return os.ErrProcessDone
	}
	cmd.WaitDelay = 2 * time.Second
	out := boundedBuffer{limit: 16 << 10, cancel: cancel}
	var stderr diagnosticBuffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Start(); err != nil {
		receipt.Push = "not_sent"
		return receipt, err
	}
	if err := cmd.Wait(); err != nil {
		if ctx.Err() == nil && !out.exceeded && rejectedPush(out.buf.Bytes(), p.Target) {
			receipt.Push = "failed"
			receipt.NonFastForward = nonFastForwardPush(out.buf.Bytes(), p.Target)
			return receipt, failure(ports.ErrHostPushFailed, "origin rejected the landed branch")
		}
		// The reason describes the transport. The remote effect stays unknown
		// until the original target is observed.
		diagnosis := ""
		if ctx.Err() == nil {
			diagnosis = diagnoseDelivery(stderr.buf.Bytes())
		}
		return receipt, failure(ports.ErrRequestUnresolved, withDiagnosis("the push outcome is unknown", diagnosis))
	}
	receipt.Push = "pushed"
	return receipt, nil
}

func rejectedPush(raw []byte, ref string) bool {
	for line := range strings.Lines(string(raw)) {
		parts := strings.Split(line, "	")
		if len(parts) == 3 && parts[0] == "!" && parts[1] == ref+":"+ref {
			// "remote failure" includes lost acknowledgements.
			return strings.HasPrefix(parts[2], "[rejected] ") || strings.HasPrefix(parts[2], "[remote rejected] ")
		}
	}
	return false
}

func nonFastForwardPush(raw []byte, ref string) bool {
	for line := range strings.Lines(string(raw)) {
		parts := strings.Split(line, "	")
		if len(parts) == 3 && parts[0] == "!" && parts[1] == ref+":"+ref {
			reason := strings.TrimSpace(parts[2])
			return reason == "[rejected] (non-fast-forward)" || reason == "[rejected] (fetch first)"
		}
	}
	return false
}

func initLandingRemote(ctx context.Context, oid ports.GitOID) (string, error) {
	format := "sha1"
	if len(oid) == 64 {
		format = "sha256"
	}
	return initDeliveryRepository(ctx, format)
}

func initDeliveryRepository(ctx context.Context, format string) (string, error) {
	root, err := os.MkdirTemp("", "ato-landing-remote-")
	if err != nil {
		return "", err
	}
	if _, err = git(ctx, root, nil, nil, "init", "--bare", "--template=", "--object-format="+format, "."); err != nil {
		os.RemoveAll(root)
		return "", err
	}
	return root, nil
}

func landingOrigin(repo ports.Repository, address, protocol string) ports.SHA256 {
	return contract.SHA256([]byte(string(repo.Key) + "\x00" + repo.Root + "\x00" + protocol + "\x00" + address))
}

func fetchLandingHead(ctx context.Context, repo ports.Repository, ref string, format ports.GitOID) (ports.GitOID, ports.SHA256, error) {
	bad := failure(ports.ErrHostPushFailed, "unable to fetch the landing target from origin")
	if _, err := git(ctx, repo.Root, nil, nil, "check-ref-format", ref); err != nil {
		return "", "", bad
	}
	address, protocol, err := remoteDeliveryEndpoint(ctx, repo)
	if err != nil {
		return "", "", bad
	}
	origin := landingOrigin(repo, address, protocol)
	root, err := initLandingRemote(ctx, format)
	if err != nil {
		return "", "", err
	}
	defer os.RemoveAll(root)
	env := append(deliveryEnvironment(protocol), "GIT_OBJECT_DIRECTORY="+filepath.Join(string(repo.Key), "objects"))
	opts := append([]string{"-c", "http.followRedirects=false", "-c", "fetch.writeCommitGraph=false", "-c", "gc.auto=0", "-c", "maintenance.auto=false"},
		hostDeliverySettings(address, protocol)...)
	var stderr diagnosticBuffer
	out, code, err := gitLimitStderr(ctx, root, env, nil, 4096, &stderr, append(opts, "ls-remote", "--exit-code", "--refs", "--", address, ref)...)
	if code == 2 {
		return "", origin, nil
	}
	if err != nil {
		return "", "", failure(ports.ErrHostPushFailed, withDiagnosis("unable to fetch the landing target from origin", diagnoseDelivery(stderr.buf.Bytes())))
	}
	var head ports.GitOID
	for line := range strings.Lines(string(out)) {
		oid, name, _ := strings.Cut(strings.TrimSpace(line), "	")
		if name == ref && contract.ValidOID(ports.GitOID(oid)) && len(oid) == len(format) && head == "" {
			head = ports.GitOID(oid)
		}
	}
	if head == "" {
		return "", "", bad
	}
	if kind, err := gitText(ctx, root, env, "cat-file", "-t", string(head)); err == nil && kind == "commit" {
		return head, origin, nil
	}
	stderr = diagnosticBuffer{}
	_, _, err = gitLimitStderr(ctx, root, env, nil, 64*1024*1024, &stderr, append(opts, "fetch", "--no-tags", "--no-recurse-submodules", "--no-auto-maintenance", "--", address, ref)...)
	if err != nil {
		return "", "", failure(ports.ErrHostPushFailed, withDiagnosis("unable to fetch the landing target from origin", diagnoseDelivery(stderr.buf.Bytes())))
	}
	value, err := gitText(ctx, root, env, "rev-parse", "--verify", "FETCH_HEAD^{commit}")
	if err != nil || !contract.ValidOID(ports.GitOID(value)) {
		return "", "", bad
	}
	return ports.GitOID(value), origin, nil
}

// LandProduct uses the durable cleanup or publication witness when the
// worktree has been retired. A present worktree must still match its product.
func (r *Repository) LandProduct(ctx context.Context, row ports.TaskRecord, q ports.LandRequest, check func(context.Context) error) (ports.LandingReceipt, error) {
	var empty ports.LandingReceipt
	task := row.Summary.Task
	p := row.Product
	if row.HostGit != nil && row.HostGit.PushPending {
		return empty, failure(ports.ErrBusy, "the original automatic push requires reconciliation")
	}
	override := q.ForceReview && (row.Summary.State == "stopped" || row.Summary.State == "blocked") && row.WorktreeState == "present"
	if task.Kind != ports.StandaloneTask || (!override && (row.Summary.State != "completed" || row.Stop || row.Summary.Blocker != nil)) || row.Summary.ForegroundClosure != nil || p == nil || p.Base != row.Spec.Base || p.Run.Task.ID != task.ID || p.Run.RunID == "" || check == nil {
		return empty, failure(ports.ErrChecksRequired, "a verified standalone product is required")
	}
	if err := r.VerifyRepository(ctx, task.Repository); err != nil {
		return empty, err
	}
	wt := ports.Worktree{Task: task, Base: p.Base, Ref: ports.TaskBranch(taskID(task))}
	c := ports.GitCandidate{Run: p.Run, Product: *p, Expected: p.Base, Ref: branchRef(taskID(task))}
	if row.WorktreeState == "present" {
		if row.Worktree == nil {
			return empty, failure(ports.ErrBindingChanged, "worktree is unavailable")
		}
		wt.Path = row.Worktree.Path
		verified, err := r.Verify(ctx, wt)
		if err != nil {
			return empty, err
		}
		if override && row.Spec.Contract.CommitOnCompletion && verified.Head != nil && *verified.Head == p.Base {
			// Review stopped before automatic publication. Prepare the checked
			// raw tree and pin it without moving the task's checkout.
			c, err = r.PrepareCommit(ctx, verified, c)
			if err != nil {
				return empty, err
			}
			c.Ref = workflowProductRef(taskID(task), p.ID)
			exists, err := workflowRefMatches(ctx, wt.Path, c.Ref, c.Commit)
			if err != nil {
				return empty, err
			}
			if !exists {
				if _, err := git(ctx, wt.Path, nil, nil, "update-ref", "--no-deref", c.Ref, string(c.Commit), strings.Repeat("0", len(c.Commit))); err != nil {
					return empty, err
				}
			}
		} else {
			retained, err := r.RetainWorkflowProduct(ctx, verified, *p, nil, false)
			if err != nil {
				return empty, err
			}
			c.Commit = *retained.Commit
			c.Ref = workflowProductRef(taskID(task), p.ID)
		}
	} else if row.WorktreeState == "removed" && p.RetainedCommit != nil {
		c.Commit = *p.RetainedCommit
	} else {
		return empty, failure(ports.ErrInvalidEvidence, "verified product is unavailable")
	}
	published := row.HostGit != nil && row.HostGit.State == ports.EffectApplied
	if row.Spec.Contract.CommitOnCompletion && (!override || published) &&
		(!published || row.HostGit.RefHead == nil || *row.HostGit.RefHead != c.Commit) {
		return empty, failure(ports.ErrHostGitConflict, "published task commit differs from the product")
	}
	if err := r.VerifyCommit(ctx, task.Repository, c.Commit); err != nil {
		return empty, err
	}
	if err := VerifyCheckTree(ctx, task.Repository, c.Commit, row.Spec.CheckFiles); err != nil {
		return empty, err
	}
	descends, err := ancestor(ctx, task.Repository.Root, p.Base, c.Commit)
	if err != nil {
		return empty, err
	}
	if !descends {
		return empty, failure(ports.ErrInvalidEvidence, "retained commit does not descend from the frozen base")
	}
	if err := directRef(ctx, task.Repository.Root, c.Ref); err != nil {
		return empty, err
	}
	head, err := optionalOID(ctx, task.Repository.Root, c.Ref)
	if err != nil {
		return empty, err
	}
	if head != c.Commit {
		return empty, failure(ports.ErrHostGitConflict, "retained ref differs from the verified commit")
	}
	if err := check(ctx); err != nil {
		return empty, err
	}
	emptyProduct, err := r.emptyLanding(ctx, wt, c)
	if err != nil {
		return empty, err
	}
	if emptyProduct {
		// An empty product still needs an eligible manual target.
		target, err := r.readLanding(ctx, wt, ports.GitCandidate{}, row.Spec.CheckFiles, true)
		if err != nil {
			return empty, err
		}
		root := task.Repository.Root
		if err := verifyLandingBase(ctx, root, p.Base, target.head); err != nil {
			return empty, err
		}
		identity, err := readLandingRefIdentity(ctx, root, string(task.Repository.Key), target.ref, false)
		if err != nil {
			return empty, err
		}
		if _, err := r.landingWorktrees(ctx, root, identity); err != nil {
			return empty, err
		}
		if err := check(ctx); err != nil {
			return empty, err
		}
		return ports.LandingReceipt{Head: c.Commit, Push: "skipped"}, nil
	}
	prior, err := r.readManualLanding(wt, c)
	if err != nil {
		return empty, err
	}
	if prior != nil {
		if prior.Commit != c.Commit {
			if row.WorktreeState != "removed" || row.Spec.Contract.CommitOnCompletion {
				return empty, failure(ports.ErrInvalidEvidence, "original manual landing uses a different commit")
			}
			c, err = recoverManualCandidate(ctx, wt, c, prior.Commit)
			if err != nil {
				return empty, err
			}
			if err := VerifyCheckTree(ctx, task.Repository, c.Commit, row.Spec.CheckFiles); err != nil {
				return empty, err
			}
		}
		target, err := r.readLanding(ctx, wt, c, row.Spec.CheckFiles, true)
		if err != nil {
			return empty, err
		}
		if !target.witnessed || !target.landed || target.ref != prior.Target || target.witness != prior.Head {
			return empty, failure(ports.ErrHostGitConflict, "original manual landing could not be verified")
		}
	}
	if row.Spec.Contract.CommitOnCompletion && published {
		// An intact automatic fallback permits a first main landing.
		modern, err := r.hasLandingProtocol(wt, c)
		if err != nil {
			return empty, err
		}
		if !modern {
			msg, err := gitText(ctx, task.Repository.Root, nil, "show", "-s", "--no-show-signature", "--format=%B", string(c.Commit))
			if err != nil {
				return empty, err
			}
			modern = strings.HasSuffix(strings.TrimSpace(msg), "\n"+landingTrailer)
		}
		if modern {
			automatic, err := r.readLanding(ctx, wt, c, row.Spec.CheckFiles, false)
			if err != nil {
				return empty, err
			}
			original := row.HostGit.Landing
			if !automatic.witnessed || automatic.ref == "refs/heads/main" && !automatic.landed ||
				original != nil && original.Target != "" &&
					(original.Target != automatic.ref || original.Head != automatic.witness) {
				return empty, failure(ports.ErrHostGitConflict, "original automatic landing could not be verified")
			}
		}
	}
	if err := r.landProduct(ctx, wt, c, row.Spec, true, check); err != nil {
		return empty, err
	}
	if err := check(ctx); err != nil {
		return empty, err
	}
	receipt, err := r.landingReceipt(ctx, wt, c, row.Spec.CheckFiles, true)
	if err != nil {
		return empty, err
	}
	if prior == nil {
		if err := r.saveManualLanding(wt, c, receipt); err != nil {
			return empty, err
		}
	}
	if !q.Push || receipt.Push == "skipped" {
		return receipt, nil
	}
	_, push, err := r.prepareLandingPush(ctx, wt, c, row.Spec.CheckFiles, true)
	if err != nil {
		return empty, err
	}
	if push == nil || push.Head != receipt.Head || push.Target != receipt.Target {
		return empty, failure(ports.ErrHostGitConflict, "manual push differs from the original landing")
	}
	return r.deliverManualLanding(ctx, wt, c, *push, row.Spec.CheckFiles, check)
}

// DeliverPublication either executes a newly committed claim or observes the
// original one. The push process inherits the task artifact directory flock.
func (r *Repository) DeliverPublication(ctx context.Context, c ports.GitCandidate, p ports.PublicationPush, start bool) (*ports.LandingReceipt, error) {
	original := c
	original.Run.RunID = p.Run
	dir, err := r.artifactDirectory(taskID(c.Run.Task), true)
	if err != nil {
		return nil, err
	}
	lock, err := openArchiveDir(dir)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return nil, failure(ports.ErrRequestUnresolved, "publication send is still active")
	}
	saved, err := r.PushReceipt(original)
	if err != nil {
		return nil, err
	}
	if saved != nil {
		if saved.Intent != p.ID || saved.Target != p.Target || saved.Head != p.Head || saved.Push == "skipped" {
			return nil, failure(ports.ErrInvalidEvidence, "push receipt differs from the original send")
		}
		return saved, nil
	}
	repo := c.Run.Task.Repository
	if !start {
		receipt, err := observeLandingPush(ctx, repo, p.LandingPush)
		if err != nil {
			return nil, err
		}
		receipt.Intent = p.ID
		if err := r.savePushReceipt(original, receipt); err != nil {
			return nil, err
		}
		return &receipt, nil
	}
	_, err = r.ObservePublicationLanding(ctx, c, &ports.LandingReceipt{Target: p.Target, Head: p.Head})
	var landing ports.LandingReceipt
	if err != nil {
		// This process has not sent anything. Preserve the disposition so
		// the same original attempt can be settled after a database failure.
		landing = ports.LandingReceipt{Target: p.Target, Head: p.Head, Push: "not_sent"}
	} else {
		landing, err = sendLanding(ctx, repo, p.LandingPush, lock)
	}
	if landing.Push == "" {
		return nil, err
	}
	landing.Intent = p.ID
	if err := r.savePushReceipt(original, landing); err != nil {
		return nil, err
	}
	return &landing, nil
}

func observeLandingPush(ctx context.Context, repo ports.Repository, p ports.LandingPush) (ports.LandingReceipt, error) {
	address, protocol, err := remoteDeliveryEndpoint(ctx, repo)
	if err != nil || landingOrigin(repo, address, protocol) != p.Remote {
		return ports.LandingReceipt{}, failure(ports.ErrRequestUnresolved, "original publication endpoint is unavailable")
	}
	observed, diagnosis := diagnoseRemoteDelivery(ctx, filepath.Join(string(repo.Key), "objects"), address, protocol, p.Head, p.Target)
	if observed.State != "verified" {
		// Every unverified state keeps the original send pending.
		reason := map[string]string{
			"not_contained":     "the original target does not contain the landed commit",
			"target_absent":     "the original target is absent from origin",
			"proof_unavailable": "the original target could not be verified consistently",
		}[observed.State]
		if reason == "" {
			reason = diagnosis
		}
		return ports.LandingReceipt{}, failure(ports.ErrRequestUnresolved, withDiagnosis("unable to confirm the original push", reason))
	}
	return ports.LandingReceipt{Target: p.Target, Head: p.Head, Push: "observed"}, nil
}
