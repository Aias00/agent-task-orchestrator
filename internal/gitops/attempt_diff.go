package gitops

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

const (
	attemptFileBytes     = 16 << 20
	attemptSnapshotBytes = 32 << 20
	attemptArtifactBytes = 2 << 20
)

var _ ports.AttemptArtifacts = (*Repository)(nil)

func (r *Repository) AttemptSnapshot(ctx context.Context, wt ports.Worktree, end bool) (ports.AttemptSnapshot, error) {
	var out ports.AttemptSnapshot
	verified, gitDir, err := r.verifyLinkedWorktree(ctx, wt)
	if err != nil {
		return out, err
	}
	spec, err := r.policy(ctx, wt)
	if err != nil {
		return out, err
	}
	// A non-publishing product includes the live index and HEAD in its
	// fingerprint. Bracket the visible-tree scan with that same observation.
	var productFingerprint string
	if end && !spec.Contract.CommitOnCompletion {
		productFingerprint, err = fingerprintWithLimit(ctx, wt, spec.SharedEnvironmentLinks, attemptFileBytes, gitDir)
		if err != nil {
			return out, err
		}
	}
	before, err := collectRawSnapshot(ctx, wt, spec.SharedEnvironmentLinks, false, nil, gitDir, wt.Base)
	if err != nil {
		return out, err
	}
	captured, err := collectRawSnapshot(ctx, wt, spec.SharedEnvironmentLinks, true, before.entries, gitDir, wt.Base)
	if err != nil {
		return out, err
	}
	if end {
		out.Product = captured.id
		if !spec.Contract.CommitOnCompletion {
			digest, err := fingerprintWithLimit(ctx, wt, spec.SharedEnvironmentLinks, attemptFileBytes, gitDir)
			if err != nil {
				return out, err
			}
			if digest != productFingerprint {
				return out, failure(ports.ErrProductChanged, "product changed while capturing attempt")
			}
			out.Product = ports.ProductID("product-" + digest)
		}
	}
	after, afterGitDir, err := r.verifyLinkedWorktree(ctx, wt)
	if err != nil {
		return out, err
	}
	if afterGitDir != gitDir || captured.id != before.id || !maps.Equal(captured.entries, before.entries) || *after.Head != *verified.Head {
		return out, failure(ports.ErrProductChanged, "worktree changed while capturing attempt")
	}
	out.Base, out.Head = wt.Base, *after.Head
	out.Tree, err = writeTree(ctx, wt.Path, captured.env, captured.entries)
	return out, err
}

type attemptArtifact struct {
	Version int               `json:"version"`
	Diff    ports.AttemptDiff `json:"diff"`
}

func (r *Repository) SaveAttemptDiff(ctx context.Context, wt ports.Worktree, diff ports.AttemptDiff) (ports.SHA256, error) {
	if diff.Task != wt.Task.ID || diff.Before == nil || diff.After == nil ||
		diff.Before.Base != wt.Base || diff.After.Base != wt.Base ||
		!oidPattern.MatchString(string(diff.Before.Tree)) || !oidPattern.MatchString(string(diff.After.Tree)) {
		return "", failure(ports.ErrInvalidEvidence, "invalid attempt snapshot binding")
	}
	verified, err := r.Verify(ctx, wt)
	if err != nil {
		return "", err
	}
	if *verified.Head != diff.After.Head {
		return "", failure(ports.ErrBindingChanged, "worktree HEAD changed after the attempt")
	}
	env, err := checkoutEnv(ctx, wt.Path)
	if err != nil {
		return "", err
	}
	spec, err := r.policy(ctx, wt)
	if err != nil {
		return "", err
	}
	with := func(options ...string) []string {
		args := append([]string{"-c", "diff.suppressBlankEmpty=false"}, diffFlags...)
		args = append(args, "--no-relative", "--ignore-submodules=none")
		args = append(args, options...)
		return append(args, string(diff.Before.Tree), string(diff.After.Tree))
	}
	pathspec := pathArgs(exclusions(spec.SharedEnvironmentLinks))
	raw, err := git(ctx, wt.Path, env, nil, append(with("--raw", "-z"), pathspec...)...)
	if err != nil {
		return "", err
	}
	records := nul(raw)
	if len(records)%2 != 0 {
		return "", failure(ports.ErrInvalidEvidence, "invalid snapshot diff status")
	}
	if len(records)/2 > diffFileLimit {
		return "", failure(ports.ErrArtifactTooLarge, "attempt diff exceeds the file limit")
	}
	stats, err := git(ctx, wt.Path, env, nil, append(with("--numstat", "-z"), pathspec...)...)
	if err != nil {
		return "", err
	}
	counts := make(map[string][2]*int, len(records)/2)
	for _, row := range nul(stats) {
		parts := strings.SplitN(row, "\t", 3)
		if len(parts) != 3 {
			return "", failure(ports.ErrInvalidEvidence, "invalid snapshot line statistics")
		}
		added, deleted, err := lineCounts(parts[:2])
		if err != nil {
			return "", err
		}
		counts[parts[2]] = [2]*int{added, deleted}
	}

	diff.Files = make([]ports.AttemptDiffFile, 0, len(records)/2)
	remaining := diffPatchLimit
	for i := 0; i < len(records); i += 2 {
		fields, name := strings.Fields(strings.TrimPrefix(records[i], ":")), records[i+1]
		if len(fields) != 5 {
			return "", failure(ports.ErrInvalidEvidence, "invalid snapshot diff entry")
		}
		if !utf8.ValidString(name) {
			return "", failure(ports.ErrInvalidEvidence, "snapshot path cannot be represented in JSON")
		}
		stat, hasStats := counts[name]
		file := ports.AttemptDiffFile{Path: name, Status: fields[4], Added: stat[0], Deleted: stat[1]}
		switch {
		case fields[0] == "120000" || fields[1] == "120000":
			file.Gap = "symlink"
		case fields[0] == "160000" || fields[1] == "160000":
			file.Gap = "submodule"
		}
		if hasStats && file.Added == nil {
			if file.Gap == "" {
				file.Gap = "binary"
			}
			diff.Files = append(diff.Files, file)
			continue
		}
		patchArgs := append(with("--patch", "--full-index", "--src-prefix=a/", "--dst-prefix=b/",
			"--unified=3", "--diff-algorithm=myers", "--inter-hunk-context=0", "--output-indicator-new=+", "--output-indicator-old=-",
			"--output-indicator-context= ", "--submodule=short"), "--", ":(top,literal)"+name)
		// A path can change from a file to a directory between the trees.
		// Exclude its descendants so this patch has exactly one path.
		for j := 1; j < len(records); j += 2 {
			if strings.HasPrefix(records[j], name+"/") {
				patchArgs = append(patchArgs, ":(exclude,top,literal)"+records[j])
			}
		}
		patch, _, err := gitLimit(ctx, wt.Path, env, nil, int64(remaining)+1, patchArgs...)
		if len(patch) > remaining {
			return "", failure(ports.ErrArtifactTooLarge, "attempt patch exceeds the byte limit")
		}
		if err != nil {
			return "", err
		}
		remaining -= len(patch)
		if utf8.Valid(patch) {
			file.Patch = string(patch)
		} else if file.Gap == "" {
			file.Gap = "non_utf8"
		}
		diff.Files = append(diff.Files, file)
	}
	data, err := json.Marshal(attemptArtifact{Version: 1, Diff: diff})
	if err != nil {
		return "", err
	}
	if len(data) > attemptArtifactBytes {
		return "", failure(ports.ErrArtifactTooLarge, "attempt artifact exceeds the byte limit")
	}
	dir, err := r.artifactDirectory(diff.Task, true)
	if err != nil {
		return "", err
	}
	id := ports.SHA256(sha(data))
	if err = writeAtomic(filepath.Join(dir, "attempt-"+string(id)+".json"), data); err != nil {
		return "", err
	}
	fd, err := os.Open(dir)
	if err != nil {
		return "", err
	}
	return id, errors.Join(fd.Sync(), fd.Close())
}

func (r *Repository) ReadAttemptDiff(ctx context.Context, expected ports.AttemptDiff) ([]ports.AttemptDiffFile, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !digestPattern.MatchString(string(expected.Artifact)) {
		return nil, failure(ports.ErrInvalidEvidence, "invalid attempt artifact digest")
	}
	dir, err := r.artifactDirectory(expected.Task, false)
	if err != nil {
		return nil, err
	}
	data, err := readRegular(filepath.Join(dir, "attempt-"+string(expected.Artifact)+".json"), attemptArtifactBytes)
	if err != nil {
		return nil, err
	}
	var stored attemptArtifact
	if sha(data) != string(expected.Artifact) || json.Unmarshal(data, &stored) != nil || stored.Version != 1 {
		return nil, failure(ports.ErrInvalidEvidence, "attempt artifact failed its digest or format check")
	}
	diff := stored.Diff
	if diff.Task != expected.Task || diff.AttemptSelector != expected.AttemptSelector || diff.Dispatch != expected.Dispatch ||
		!sameAttemptGeneration(diff.Generation, expected.Generation) ||
		expected.Before == nil || expected.After == nil || diff.Before == nil || diff.After == nil ||
		*diff.Before != *expected.Before || *diff.After != *expected.After {
		return nil, failure(ports.ErrBindingChanged, "attempt artifact differs from the ledger")
	}
	return diff.Files, nil
}

func sameAttemptGeneration(a, b *ports.Generation) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}
