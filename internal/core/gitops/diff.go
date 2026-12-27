package gitops

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"golang.org/x/sys/unix"
)

const diffFileLimit = 200
const diffPatchLimit = 256 * 1024
const diffDirectLimit = 1024 * 1024

var diffFlags = []string{"diff", "--no-renames", "--no-ext-diff", "--no-textconv", "--no-color", "--ignore-submodules=dirty"}
var testName = regexp.MustCompile(`(?:_test|\.test|\.spec|Tests?)\.[^.]+$`)

type ReviewDiff struct {
	Diff              ports.DiffView
	Gaps              map[string]string
	CollectionGaps    []string
	PatchDecodingLoss bool
}

func (r *Repository) Diff(ctx context.Context, wt ports.Worktree, patch bool) (ports.DiffView, error) {
	out, err := r.collectDiff(ctx, wt, nil, patch, false, false)
	if len(out.Diff.Files) > diffFileLimit {
		out.Diff.Files = out.Diff.Files[:diffFileLimit]
	}
	return out.Diff, err
}

// DiffRetained reads an already bound product independently of the removed
// checkout's branch, which may have had later commits at cleanup time.
func (r *Repository) DiffRetained(ctx context.Context, wt ports.Worktree, commit ports.GitOID, patch bool) (ports.DiffView, error) {
	out, err := r.collectDiff(ctx, wt, &commit, patch, false, false)
	if len(out.Diff.Files) > diffFileLimit {
		out.Diff.Files = out.Diff.Files[:diffFileLimit]
	}
	return out.Diff, err
}

func (r *Repository) FullDiff(ctx context.Context, wt ports.Worktree) (ports.DiffView, error) {
	out, err := r.collectDiff(ctx, wt, nil, false, false, true)
	return out.Diff, err
}

func (r *Repository) CollectReviewDiff(ctx context.Context, wt ports.Worktree) (ReviewDiff, error) {
	return r.collectDiff(ctx, wt, nil, true, true, true)
}

func (r *Repository) collectDiff(ctx context.Context, wt ports.Worktree, retained *ports.GitOID, patch, review, hidden bool) (ReviewDiff, error) {
	out := ReviewDiff{Diff: ports.DiffView{Base: wt.Base}}
	if review {
		out.Gaps = map[string]string{}
		out.CollectionGaps = []string{}
	}
	if err := r.binding(wt); err != nil {
		return out, err
	}
	spec, err := r.policy(ctx, wt)
	if err != nil {
		return out, err
	}
	baselineWorktree := wt
	if spec.Contract.CommitOnCompletion {
		baselineWorktree, err = r.landingBaseline(wt)
		if err != nil {
			return out, err
		}
	}
	root := wt.Path
	revs := []string{string(baselineWorktree.Base)}
	_, statErr := os.Lstat(root)
	removed := retained != nil || errors.Is(statErr, os.ErrNotExist)
	if removed {
		root = wt.Task.Repository.Root
		if err = verifyRoot(ctx, root, wt.Task.Repository.Key); err != nil {
			return out, err
		}
		ref := branchRef(taskID(wt.Task))
		if retained == nil {
			if err = directRef(ctx, root, ref); err != nil {
				return out, err
			}
		} else {
			ref = string(*retained)
			if !oidPattern.MatchString(ref) {
				return out, failure(ports.ErrInvalidEvidence, "invalid retained product commit")
			}
		}
		head, err := gitText(ctx, root, nil, "rev-parse", "--verify", ref+"^{commit}")
		if err != nil || !oidPattern.MatchString(head) {
			return out, failure(ports.ErrBindingChanged, "retained task commit is unavailable")
		}
		revs = append(revs, head)
	} else if _, err = r.Verify(ctx, wt); err != nil {
		return out, err
	}
	env, err := checkoutEnv(ctx, root)
	if err != nil {
		return out, err
	}
	excludes := exclusions(spec.SharedEnvironmentLinks)
	direct := map[string]bool{}
	baseline := entries{}
	if !removed {
		other, err := git(ctx, root, env, nil, "ls-files", "--others", "--exclude-standard", "-z")
		if err != nil {
			return out, err
		}
		for _, p := range nul(other) {
			if !excluded(p, spec.SharedEnvironmentLinks, false) {
				direct[p] = true
			}
		}
		if hidden {
			flags, err := git(ctx, root, env, nil, "ls-files", "-v", "-z")
			if err != nil {
				return out, err
			}
			for _, row := range nul(flags) {
				if len(row) < 3 {
					return out, failure(ports.ErrInvalidEvidence, "invalid Git index flag")
				}
				flag, name := row[0], row[2:]
				if (flag == 'S' || flag >= 'a' && flag <= 'z') && !excluded(name, spec.SharedEnvironmentLinks, false) {
					direct[name] = false
				}
			}
		}
		if len(direct) > 0 {
			raw, err := git(ctx, root, env, nil, "ls-tree", "-rz", "--full-tree", string(baselineWorktree.Base))
			if err != nil {
				return out, err
			}
			baseline, err = readEntries(raw, false)
			if err != nil {
				return out, err
			}
			for _, name := range sortedKeys(direct) {
				_, tracked := baseline[name]
				if tracked || !direct[name] {
					excludes = append(excludes, name)
				}
			}
		}
	}
	with := func(omit []string, options ...string) []string {
		args := append(append([]string{}, diffFlags...), options...)
		args = append(args, revs...)
		return append(args, pathArgs(omit)...)
	}
	raw, err := git(ctx, root, env, nil, with(excludes, "--raw", "-z")...)
	if err != nil {
		return out, err
	}
	rawParts := nul(raw)
	if len(rawParts)%2 != 0 {
		return out, failure(ports.ErrInvalidEvidence, "invalid raw Git diff")
	}
	states := make(map[string]string, len(rawParts)/2)
	for i := 0; i < len(rawParts); i += 2 {
		name, fields := rawParts[i+1], strings.Fields(strings.TrimPrefix(rawParts[i], ":"))
		if len(fields) != 5 {
			return out, failure(ports.ErrInvalidEvidence, "invalid Git diff status")
		}
		state := fields[4]
		if state != "A" && state != "D" {
			state = "M"
		}
		states[name] = state
		if review {
			if fields[0] == "120000" || fields[1] == "120000" {
				out.Gaps[name] = "symlink"
			} else if fields[0] == "160000" || fields[1] == "160000" {
				out.Gaps[name] = "submodule"
			}
		}
	}
	rows := map[string]ports.DiffFile{}
	stats, err := git(ctx, root, env, nil, with(excludes, "--numstat", "-z")...)
	if err != nil {
		if !review {
			return out, err
		}
		out.CollectionGaps = append(out.CollectionGaps, "line_statistics_unavailable")
	}
	for name, state := range states {
		rows[name] = diffRow(name, state, nil, nil, false)
	}
	for _, line := range nul(stats) {
		fields := strings.SplitN(line, "\t", 3)
		if len(fields) != 3 {
			return out, failure(ports.ErrInvalidEvidence, "invalid Git line statistics")
		}
		name := fields[2]
		state := states[name]
		if state == "" {
			state = "M"
		}
		added, deleted, err := lineCounts(fields[:2])
		if err != nil {
			return out, err
		}
		rows[name] = diffRow(name, state, added, deleted, added == nil)
	}
	var presented []byte
	truncated := false
	if patch {
		omit := append(append([]string{}, excludes...), sortedKeys(out.Gaps)...)
		presented, _, err = gitLimit(ctx, root, env, nil, diffPatchLimit+1, with(omit, "--patch")...)
		if len(presented) > diffPatchLimit {
			truncated = true
			presented = presented[:diffPatchLimit]
		} else if err != nil {
			if !review {
				return out, err
			}
			presented = nil
			out.CollectionGaps = append(out.CollectionGaps, "tracked_patch_unavailable")
		}
	}
	if len(direct) > 0 {
		fd, err := worktreeFD(root)
		if err != nil {
			return out, err
		}
		defer unix.Close(fd)
		for _, name := range sortedKeys(direct) {
			row, hunk, gap, overflow, err := directDiff(ctx, root, env, fd, name, baseline[name], patch && !truncated, review)
			if review && errors.Is(err, os.ErrPermission) {
				gap = "permission_denied"
				state := "A"
				if baseline[name].oid != "" {
					state = "M"
				}
				result := diffRow(name, state, nil, nil, false)
				row, err = &result, nil
			}
			if err != nil {
				return out, err
			}
			if row == nil {
				continue
			}
			rows[name] = *row
			if review && gap != "" {
				out.Gaps[name] = gap
			}
			if patch && !truncated {
				room := diffPatchLimit - len(presented)
				presented = append(presented, hunk[:min(room, len(hunk))]...)
				truncated = overflow || len(hunk) > room
			}
		}
	}
	if !removed && spec.Contract.CommitOnCompletion {
		product, err := rawSnapshot(ctx, baselineWorktree, spec.SharedEnvironmentLinks, false, nil)
		if err != nil {
			return out, err
		}
		selected := delta(product.baseline, product.entries)
		mismatch := len(selected) != len(rows)
		for _, row := range selected {
			if rows[row.Path].Status != row.Status {
				mismatch = true
			}
		}
		if mismatch {
			filtered := make(map[string]ports.DiffFile, len(selected))
			for _, row := range selected {
				shown, ok := rows[row.Path]
				if !ok || shown.Status != row.Status {
					shown = diffRow(row.Path, row.Status, nil, nil, false)
				}
				filtered[row.Path] = shown
			}
			rows = filtered
			presented = nil
			truncated = patch && !review
			if review {
				out.Gaps = map[string]string{}
				for name := range rows {
					out.Gaps[name] = "inspect_raw_product"
				}
				out.CollectionGaps = append(out.CollectionGaps, "git_diff_differs_from_raw_product")
			}
		}
	}
	files := make([]ports.DiffFile, 0, len(rows))
	for _, name := range sortedKeys(rows) {
		files = append(files, rows[name])
	}
	out.Diff.Files = files
	if patch {
		rendered := bytes.ToValidUTF8(presented, []byte("\uFFFD"))
		if len(rendered) > diffPatchLimit {
			truncated = true
			rendered = rendered[:diffPatchLimit]
			for len(rendered) > 0 && !utf8.Valid(rendered) {
				rendered = rendered[:len(rendered)-1]
			}
		}
		out.PatchDecodingLoss = !bytes.Equal(presented, rendered)
		out.Diff.Patch = rendered
	}
	out.Diff.Truncated = truncated
	out.Diff.Summary, err = diffSummary(wt.Base, files)
	return out, err
}

func lineCounts(fields []string) (*int, *int, error) {
	if fields[0] == "-" && fields[1] == "-" {
		return nil, nil, nil
	}
	added, err := strconv.Atoi(fields[0])
	if err != nil || added < 0 {
		return nil, nil, failure(ports.ErrInvalidEvidence, "invalid added line count")
	}
	deleted, err := strconv.Atoi(fields[1])
	if err != nil || deleted < 0 {
		return nil, nil, failure(ports.ErrInvalidEvidence, "invalid deleted line count")
	}
	return &added, &deleted, nil
}

func diffRow(name, status string, added, deleted *int, binary bool) ports.DiffFile {
	return ports.DiffFile{Path: name, Status: status, Added: added, Deleted: deleted, Binary: &binary}
}

func directDiff(ctx context.Context, root string, env []string, fd int, name string, old entry, patch, review bool) (*ports.DiffFile, []byte, string, bool, error) {
	file, err := readVisible(fd, name, diffDirectLimit+1)
	if err != nil {
		return nil, nil, "", false, err
	}
	state := "A"
	if old.oid != "" {
		state = "M"
	}
	makeRow := func(gap string, binary, overflow bool) (*ports.DiffFile, []byte, string, bool, error) {
		row := diffRow(name, state, nil, nil, binary)
		return &row, nil, gap, overflow, nil
	}
	if file == nil {
		if old.oid == "" {
			return nil, nil, "", false, nil
		}
		state = "D"
		return makeRow("worktree_path_unavailable", false, false)
	}
	if review {
		switch {
		case old.mode == "120000" || file.kind == unix.S_IFLNK:
			return makeRow("symlink", false, false)
		case old.mode == "160000":
			return makeRow("submodule", false, false)
		case file.kind != unix.S_IFREG:
			return makeRow("non_regular_entry", false, false)
		}
	}
	if file.kind != unix.S_IFREG && file.kind != unix.S_IFLNK {
		return nil, nil, "", false, nil
	}
	if len(file.data) > diffDirectLimit {
		return makeRow("file_exceeds_collection_limit", bytes.ContainsRune(file.data, 0), !review)
	}
	var before []byte
	beforeLabel := "/dev/null"
	if old.mode == "160000" {
		before = []byte("Subproject commit " + old.oid + "\n")
	} else if old.oid != "" {
		data, _, err := gitLimit(ctx, root, env, nil, diffDirectLimit+1, "cat-file", "blob", old.oid)
		if len(data) > diffDirectLimit {
			return makeRow("file_exceeds_collection_limit", bytes.ContainsRune(file.data, 0), !review)
		}
		if err != nil {
			return nil, nil, "", false, err
		}
		before = data
	}
	if old.oid != "" {
		if old.mode == file.mode() && bytes.Equal(before, file.data) {
			return nil, nil, "", false, nil
		}
		beforeLabel = "a/" + name
	}
	afterLabel := "b/" + name
	if file.kind == unix.S_IFLNK {
		target := string(file.data)
		joined := path.Join(path.Dir(name), target)
		if path.IsAbs(target) || joined == ".." || strings.HasPrefix(joined, "../") {
			target = "[external symlink]"
		}
		row := diffRow(name, state, nil, nil, true)
		if !patch {
			return &row, nil, "", false, nil
		}
		return &row, fmt.Appendf(nil, "--- %s\n+++ %s\n@@ -0,0 +1 @@\n+%s\n", beforeLabel, afterLabel, target), "", false, nil
	}
	if bytes.ContainsRune(before, 0) || bytes.ContainsRune(file.data, 0) {
		row := diffRow(name, state, nil, nil, true)
		if !patch {
			return &row, nil, "", false, nil
		}
		return &row, fmt.Appendf(nil, "Binary files %s and %s differ\n", beforeLabel, afterLabel), "", false, nil
	}
	added, deleted, hunk, err := directTextDiff(ctx, before, file.data, beforeLabel, afterLabel, patch)
	if err != nil {
		return nil, nil, "", false, err
	}
	row := diffRow(name, state, &added, &deleted, false)
	if patch && old.mode != file.mode() && (review || len(before) == 0 && len(file.data) == 0) {
		header := fmt.Sprintf("diff --git a/%s b/%s\n", name, name)
		if old.mode == "" {
			header += "new file mode " + file.mode() + "\n"
		} else {
			header += "old mode " + old.mode + "\nnew mode " + file.mode() + "\n"
		}
		hunk = append([]byte(header), hunk...)
	}
	return &row, hunk, "", len(hunk) > diffPatchLimit, nil
}

func directTextDiff(ctx context.Context, before, after []byte, left, right string, patch bool) (int, int, []byte, error) {
	if bytes.Equal(before, after) {
		return 0, 0, nil, nil
	}
	if len(before) == 0 && !patch {
		count := bytes.Count(after, []byte{'\n'})
		if after[len(after)-1] != '\n' {
			count++
		}
		return count, 0, nil, nil
	}
	tmp, err := os.MkdirTemp("", "ato-diff-")
	if err != nil {
		return 0, 0, nil, err
	}
	defer os.RemoveAll(tmp)
	for name, data := range map[string][]byte{"old": before, "new": after} {
		if err = os.WriteFile(filepath.Join(tmp, name), data, 0600); err != nil {
			return 0, 0, nil, err
		}
	}
	base := []string{"diff", "--no-index", "--no-color", "--no-ext-diff", "--no-textconv", "--text"}
	args := append(append([]string{}, base...), "--numstat", "-z", "--", "old", "new")
	stats, status, err := gitLimit(ctx, tmp, nil, nil, 4096, args...)
	if status != 1 && err != nil {
		return 0, 0, nil, err
	}
	parts := strings.SplitN(string(stats), "\t", 3)
	if len(parts) != 3 {
		return 0, 0, nil, failure(ports.ErrInvalidEvidence, "direct Git diff has invalid line statistics")
	}
	added, deleted, err := lineCounts(parts[:2])
	if err != nil || added == nil {
		return 0, 0, nil, failure(ports.ErrInvalidEvidence, "direct text diff has invalid line counts")
	}
	if !patch {
		return *added, *deleted, nil, nil
	}
	raw, status, err := gitLimit(ctx, tmp, nil, nil, diffPatchLimit+1, append(base, "--patch", "--", "old", "new")...)
	if status != 1 && len(raw) <= diffPatchLimit && err != nil {
		return 0, 0, nil, err
	}
	hunkStart := bytes.Index(raw, []byte("\n@@"))
	if hunkStart < 0 {
		return *added, *deleted, nil, failure(ports.ErrInvalidEvidence, "direct Git diff has no text hunk")
	}
	hunk := fmt.Appendf(nil, "--- %s\n+++ %s\n", left, right)
	hunk = append(hunk, raw[hunkStart+1:]...)
	return *added, *deleted, hunk, nil
}

func diffSummary(base ports.GitOID, rows []ports.DiffFile) (ports.JSONDocument, error) {
	view := map[string]any{"base": base, "truncated": len(rows) > diffFileLimit}
	added, deleted := 0, 0
	for _, change := range []struct{ status, name string }{{"A", "added"}, {"M", "modified"}, {"D", "deleted"}} {
		names, tests := []string{}, []string{}
		for _, row := range rows {
			if row.Status != change.status {
				continue
			}
			if row.Added != nil {
				added += *row.Added
			}
			if row.Deleted != nil {
				deleted += *row.Deleted
			}
			names = append(names, row.Path)
			if IsTestPath(row.Path) {
				tests = append(tests, row.Path)
			}
		}
		view[change.name+"_count"] = len(names)
		view["files_"+change.name] = names[:min(len(names), diffFileLimit)]
		if change.status != "A" {
			view["tests_"+change.name] = tests[:min(len(tests), diffFileLimit)]
		}
	}
	view["lines_added"], view["lines_deleted"] = added, deleted
	return json.Marshal(view)
}

func IsTestPath(name string) bool {
	parts := strings.Split(name, "/")
	for _, part := range parts[:len(parts)-1] {
		switch part {
		case "test", "tests", "__tests__", "spec", "specs":
			return true
		}
	}
	stem := parts[len(parts)-1]
	return strings.HasPrefix(stem, "test_") || testName.MatchString(stem)
}

// CompareTrees reads a bounded file list for two trees pinned by the caller.
func (r *Repository) CompareTrees(ctx context.Context, repo ports.Repository, before, after ports.GitOID) (ports.DiffView, error) {
	view := ports.DiffView{Base: before}
	if !oidPattern.MatchString(string(before)) || !oidPattern.MatchString(string(after)) {
		return view, failure(ports.ErrInvalidEvidence, "invalid acceptance tree")
	}
	if err := verifyRoot(ctx, repo.Root, repo.Key); err != nil {
		return view, err
	}
	args := append(append([]string{}, diffFlags...), "--name-status", "-z", string(before)+"^{tree}", string(after)+"^{tree}", "--")
	raw, _, err := gitLimit(ctx, repo.Root, nil, nil, diffPatchLimit, args...)
	if err != nil && len(raw) != diffPatchLimit {
		return view, err
	}
	fields := nul(raw)
	view.Truncated = len(raw) == diffPatchLimit || len(fields)/2 > diffFileLimit
	for i := 0; i+1 < len(fields) && len(view.Files) < diffFileLimit; i += 2 {
		if i+2 == len(fields) && len(raw) == diffPatchLimit && raw[len(raw)-1] != 0 {
			break
		}
		view.Files = append(view.Files, diffRow(fields[i+1], fields[i], nil, nil, false))
	}
	return view, nil
}
