package gitops

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

const maxRepairFile = 32 << 10

var repairIdentity = []string{"GIT_AUTHOR_NAME=ATO Host", "GIT_AUTHOR_EMAIL=ato-host@local",
	"GIT_COMMITTER_NAME=ATO Host", "GIT_COMMITTER_EMAIL=ato-host@local",
	"GIT_AUTHOR_DATE=2000-01-01T00:00:00+00:00", "GIT_COMMITTER_DATE=2000-01-01T00:00:00+00:00"}

var (
	repairPath   = regexp.MustCompile(`^[a-zA-Z0-9_.-]+(/[a-zA-Z0-9_.-]+)*$`)
	repairMarker = regexp.MustCompile(`(?m)^(<{7,}|={7,}|>{7,}|\|{7,})([[:space:]]|$)`)
)

type ConflictFile struct {
	Base   string `json:"base"`
	Ours   string `json:"ours"`
	Theirs string `json:"theirs"`
}

// ConflictWitness records the untouched conflicted index and checkout. The worker
// only receives the three regular-text blobs for each unresolved path.
type ConflictWitness struct {
	index  []byte
	files  map[string]string
	stages map[string]map[string]string
}

func (w ConflictWitness) Digest() (string, error) {
	doc, err := canonical([]any{sha(w.index), w.files})
	return sha(doc), err
}

func conflictError(code ports.ErrorCode) error {
	return failure(code, "conflict repair evidence failed")
}

func (r *Repository) WitnessConflict(ctx context.Context, wt ports.Worktree, prior, incoming ports.GitOID) (ConflictWitness, error) {
	var out ConflictWitness
	head, err := r.branchHead(ctx, wt)
	if err != nil || head != prior {
		return out, conflictError("REPAIR_STALE")
	}
	merge, err := gitText(ctx, wt.Path, nil, "rev-parse", "--verify", "MERGE_HEAD")
	if err != nil || merge != string(incoming) {
		return out, conflictError("REPAIR_STALE")
	}
	out.index, err = git(ctx, wt.Path, nil, nil, "ls-files", "-s", "-z")
	if err != nil {
		return out, err
	}
	flags, err := git(ctx, wt.Path, nil, nil, "ls-files", "-v", "-z")
	if err != nil {
		return out, err
	}
	for _, row := range nul(flags) {
		if row != "" && (row[0] == 'S' || row[0] >= 'a' && row[0] <= 'z') {
			return out, conflictError("REPAIR_STALE")
		}
	}
	out.stages, out.files = map[string]map[string]string{}, map[string]string{}
	for _, line := range nul(out.index) {
		left, name, ok := strings.Cut(line, "\t")
		parts := strings.Fields(left)
		if !ok || len(parts) != 3 {
			return out, conflictError("REPAIR_INVALID_EVIDENCE")
		}
		if parts[2] == "0" {
			continue
		}
		if !safeConflictPath(name) || parts[0] != "100644" || !oidPattern.MatchString(parts[1]) {
			return out, conflictError("REPAIR_UNSUPPORTED_PATH")
		}
		if out.stages[name] == nil {
			out.stages[name] = map[string]string{}
		}
		out.stages[name][parts[2]] = parts[1]
	}
	if len(out.stages) == 0 || len(out.stages) > 32 {
		return out, conflictError("REPAIR_UNSUPPORTED_PATH")
	}
	env, err := checkoutEnv(ctx, wt.Path)
	if err != nil {
		return out, err
	}
	dirty, err := git(ctx, wt.Path, env, nil, "diff", "--no-ext-diff", "--no-textconv", "--name-only", "-z")
	if err != nil {
		return out, err
	}
	dirtyPaths := make(map[string]bool)
	for _, name := range nul(dirty) {
		dirtyPaths[name] = true
	}
	if len(dirtyPaths) != len(out.stages) {
		return out, conflictError("REPAIR_STALE")
	}
	for name := range dirtyPaths {
		stages := out.stages[name]
		if len(stages) != 3 || stages["1"] == "" || stages["2"] == "" || stages["3"] == "" {
			return out, conflictError("REPAIR_UNSUPPORTED_PATH")
		}
		data, err := ReadConflictFile(wt.Path, name)
		if err != nil || !repairMarker.Match(data) {
			return out, conflictError("REPAIR_UNSUPPORTED_PATH")
		}
		out.files[name] = string(data)
	}
	others, err := git(ctx, wt.Path, env, nil, "ls-files", "--others", "-z")
	if err != nil || len(others) != 0 {
		return out, conflictError("REPAIR_STALE")
	}
	return out, nil
}

func safeConflictPath(name string) bool {
	if !repairPath.MatchString(name) {
		return false
	}
	for _, part := range strings.Split(strings.ToLower(name), "/") {
		if part == "." || part == ".." || part == ".git" || part == ".gitattributes" {
			return false
		}
	}
	return true
}

// ReadConflictFile accepts only bounded regular text in a verified checkout.
func ReadConflictFile(dir, name string) ([]byte, error) {
	if !safeConflictPath(name) {
		return nil, conflictError("REPAIR_UNSUPPORTED_PATH")
	}
	path := filepath.Join(dir, name)
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || resolved != path {
		return nil, conflictError("REPAIR_UNSUPPORTED_PATH")
	}
	entry, err := os.Lstat(path)
	if err != nil || !entry.Mode().IsRegular() || entry.Size() > maxRepairFile {
		return nil, conflictError("REPAIR_UNSUPPORTED_PATH")
	}
	system, ok := entry.Sys().(*syscall.Stat_t)
	if !ok || system.Nlink != 1 {
		return nil, conflictError("REPAIR_UNSUPPORTED_PATH")
	}
	data, err := os.ReadFile(path)
	if err != nil || !repairText(data) {
		return nil, conflictError("REPAIR_UNSUPPORTED_PATH")
	}
	return data, nil
}

func repairText(data []byte) bool {
	return len(data) <= maxRepairFile && utf8.Valid(data) && bytes.IndexByte(data, 0) < 0
}

func (r *Repository) ReplayConflict(ctx context.Context, proof, authority ports.Worktree, prior, incoming ports.GitOID,
	paths []string) (ConflictWitness, map[string]ConflictFile, error) {
	var empty ConflictWitness
	first, err := r.WitnessConflict(ctx, authority, prior, incoming)
	if err != nil {
		return empty, nil, err
	}
	if len(paths) != len(first.stages) {
		return empty, nil, conflictError("REPAIR_STALE")
	}
	for _, name := range paths {
		if first.stages[name] == nil {
			return empty, nil, conflictError("REPAIR_STALE")
		}
	}
	env, err := checkoutEnv(ctx, proof.Path)
	if err != nil {
		return empty, nil, err
	}
	env = append(env, repairIdentity...)
	_, code, _ := gitLimit(ctx, proof.Path, env, nil, 4<<20,
		"-c", "commit.gpgsign=false", "-c", "rerere.enabled=false", "-c", "merge.autoStash=false",
		"merge", "--no-ff", "--no-edit", "--no-verify", "-s", "ort", string(incoming))
	if code != 1 {
		return empty, nil, conflictError("REPAIR_STALE")
	}
	second, err := r.WitnessConflict(ctx, proof, prior, incoming)
	if err != nil {
		return empty, nil, err
	}
	a, err1 := first.Digest()
	b, err2 := second.Digest()
	if err1 != nil || err2 != nil || a != b {
		return empty, nil, conflictError("REPAIR_STALE")
	}
	files := map[string]ConflictFile{}
	for path, stages := range second.stages {
		versions := make([]string, 0, 3)
		for _, stage := range []string{"1", "2", "3"} {
			oid := stages[stage]
			size, err := gitText(ctx, proof.Path, nil, "cat-file", "-s", oid)
			n, parse := strconv.Atoi(size)
			if err != nil || parse != nil || n > maxRepairFile {
				return empty, nil, conflictError("REPAIR_UNSUPPORTED_PATH")
			}
			data, _, err := gitLimit(ctx, proof.Path, nil, nil, maxRepairFile, "cat-file", "blob", oid)
			if err != nil || !repairText(data) {
				return empty, nil, conflictError("REPAIR_UNSUPPORTED_PATH")
			}
			versions = append(versions, string(data))
		}
		files[path] = ConflictFile{versions[0], versions[1], versions[2]}
	}
	return first, files, nil
}

func (r *Repository) BuildConflictCandidate(ctx context.Context, wt ports.Worktree, prior, incoming ports.GitOID,
	w ConflictWitness, files map[string]string) (ports.GitOID, error) {
	if len(files) != len(w.files) {
		return "", conflictError("REPAIR_INVALID_CONTENT")
	}
	names := sortedKeys(files)
	for _, name := range names {
		content := files[name]
		old, ok := w.files[name]
		if !ok || content == old || !repairText([]byte(content)) || repairMarker.MatchString(content) {
			return "", conflictError("REPAIR_INVALID_CONTENT")
		}
	}
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(wt.Path, name), []byte(files[name]), 0600); err != nil {
			return "", err
		}
	}
	env, err := checkoutEnv(ctx, wt.Path)
	if err != nil {
		return "", err
	}
	if _, err = git(ctx, wt.Path, env, nil, append([]string{"--literal-pathspecs", "add", "--"}, names...)...); err != nil {
		return "", err
	}
	after, err := git(ctx, wt.Path, env, nil, "ls-files", "-s", "-z")
	if err != nil {
		return "", err
	}
	unaffected := func(data []byte) string {
		var out strings.Builder
		for _, line := range nul(data) {
			_, name, _ := strings.Cut(line, "\t")
			if _, ok := files[name]; !ok {
				out.WriteString(line)
				out.WriteByte(0)
			}
		}
		return out.String()
	}
	if unaffected(after) != unaffected(w.index) {
		return "", conflictError("REPAIR_INVALID_CONTENT")
	}
	for name, content := range files {
		data, err := git(ctx, wt.Path, env, nil, "cat-file", "blob", ":"+name)
		if err != nil || string(data) != content {
			return "", conflictError("REPAIR_INVALID_CONTENT")
		}
	}
	tree, err := gitText(ctx, wt.Path, env, "write-tree")
	if err != nil {
		return "", err
	}
	env = append(env, repairIdentity...)
	raw, err := git(ctx, wt.Path, env, []byte("ATO conflict repair\n"), "-c", "commit.gpgsign=false",
		"commit-tree", tree, "-p", string(prior), "-p", string(incoming))
	commit := ports.GitOID(strings.TrimSpace(string(raw)))
	if err != nil || !oidPattern.MatchString(string(commit)) {
		return "", conflictError("REPAIR_INVALID_EVIDENCE")
	}
	_, err = git(ctx, wt.Path, env, nil, "reset", "--hard", string(commit))
	return commit, err
}

func (r *Repository) ConflictCandidateClean(ctx context.Context, wt ports.Worktree, commit ports.GitOID) bool {
	head, err := r.branchHead(ctx, wt)
	if err != nil || head != commit {
		return false
	}
	_, code, _ := gitLimit(ctx, wt.Path, nil, nil, 4096, "rev-parse", "--verify", "--quiet", "MERGE_HEAD")
	if code != 1 {
		return false
	}
	env, err := checkoutEnv(ctx, wt.Path)
	if err != nil {
		return false
	}
	status, err := git(ctx, wt.Path, env, nil, "status", "--porcelain=v1", "-z", "--untracked-files=all")
	return err == nil && len(status) == 0
}

func ConflictRepairRef(key string) string { return "refs/ato/conflict-repairs/" + sha([]byte(key)) }

func (r *Repository) RetainConflictCandidate(ctx context.Context, wt ports.Worktree, key string, commit ports.GitOID) error {
	if !r.ConflictCandidateClean(ctx, wt, commit) {
		return conflictError("REPAIR_CHECKS_FAILED")
	}
	_, err := git(ctx, wt.Path, nil, nil, "update-ref", "--no-deref", ConflictRepairRef(key), string(commit), strings.Repeat("0", len(commit)))
	return err
}

func (r *Repository) ApplyConflictCandidate(ctx context.Context, wt ports.Worktree, key, witness string, prior, incoming, commit ports.GitOID) error {
	ref := ConflictRepairRef(key)
	if err := directRef(ctx, wt.Path, ref); err != nil {
		return err
	}
	got, err := gitText(ctx, wt.Path, nil, "rev-parse", "--verify", ref)
	if err != nil || got != string(commit) {
		return conflictError("REPAIR_STALE")
	}
	parents, err := gitText(ctx, wt.Path, nil, "show", "-s", "--format=%P", string(commit))
	if err != nil || parents != fmt.Sprintf("%s %s", prior, incoming) {
		return conflictError("REPAIR_STALE")
	}
	if r.ConflictCandidateClean(ctx, wt, commit) {
		return nil
	}
	current, err := r.WitnessConflict(ctx, wt, prior, incoming)
	if err != nil {
		return err
	}
	digest, err := current.Digest()
	if err != nil || digest != witness {
		return conflictError("REPAIR_STALE")
	}
	env, err := checkoutEnv(ctx, wt.Path)
	if err != nil {
		return err
	}
	_, err = git(ctx, wt.Path, env, nil, "reset", "--hard", string(commit))
	return err
}

func (r *Repository) RemoveConflictProof(ctx context.Context, wt ports.Worktree) error {
	if err := r.Remove(ctx, wt); err != nil {
		return err
	}
	ref := "refs/heads/" + wt.Ref
	head, code, err := gitLimit(ctx, wt.Task.Repository.Root, nil, nil, 4096, "rev-parse", "--verify", "--quiet", ref)
	if code == 1 {
		return nil
	}
	if err != nil {
		return err
	}
	if err = directRef(ctx, wt.Task.Repository.Root, ref); err != nil {
		return err
	}
	_, err = git(ctx, wt.Task.Repository.Root, nil, nil, "update-ref", "--no-deref", "-d", ref, strings.TrimSpace(string(head)))
	return err
}
