package gitops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func previewInput(repo ports.Repository, mode PreviewMode, base ports.GitOID, commits ...ports.GitOID) MergePreviewInput {
	in := MergePreviewInput{Repository: repo.Key, Base: base, Algorithm: PreviewAlgorithm, Mode: mode}
	if mode == PreviewOrdered {
		in.Integration = "task-0123456789abcdef0123456789abcdef"
	}
	for _, id := range commits {
		in.Candidates = append(in.Candidates, PreviewCandidate{Source: "explicit", Commit: id})
	}
	return in
}

func TestMergePreviewHistory(t *testing.T) {
	ctx := t.Context()
	root, err := gitText(ctx, ".", nil, "rev-parse", "--show-toplevel")
	if err != nil {
		t.Skip("source history unavailable")
	}
	common, err := gitText(ctx, root, nil, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		t.Fatal(err)
	}
	common, err = filepath.EvalSymlinks(common)
	if err != nil {
		t.Fatal(err)
	}
	repo := ports.Repository{Root: root, Key: ports.RepoKey(common)}
	var ids []ports.GitOID
	for _, prefix := range []string{"e78b87f5", "70428234", "d9075afb"} {
		id, err := gitText(ctx, root, nil, "rev-parse", "--verify", prefix+"^{commit}")
		if err != nil {
			t.Skipf("historical replay unavailable, missing %s", prefix)
		}
		ids = append(ids, ports.GitOID(id))
	}
	got := new(Repository).PreviewMerge(ctx, repo, previewInput(repo, PreviewPair, ids[0], ids[1:]...))
	t.Logf("history %v: %s shared=%d conflict=%d automatic=%v", ids, got.Status, len(got.Shared), len(got.Conflicts), got.Automatic)
	if got.Status != PreviewConflict || !got.PathsComplete || len(got.Shared) != 7 || len(got.Conflicts) != 5 ||
		!slices.Equal(got.Automatic, []string{"docs/colocated-http.md", "internal/transport/http/workbench.go"}) {
		t.Fatalf("historical replay: %+v", got)
	}
}

type previewFixture struct {
	t    *testing.T
	r    *Repository
	wt   ports.Worktree
	repo ports.Repository
}

func newPreviewFixture(t *testing.T) previewFixture {
	r, wt, spec := syntheticRepository(t, false)
	return previewFixture{t, r, wt, spec.Repo}
}

func (f previewFixture) git(root string, args ...string) string {
	f.t.Helper()
	out, err := gitText(f.t.Context(), root, nil, args...)
	if err != nil {
		f.t.Fatalf("git %q: %v", args, err)
	}
	return out
}

func (f previewFixture) commit(base ports.GitOID, changes map[string]string) ports.GitOID {
	f.t.Helper()
	root := f.repo.Root
	f.git(root, "checkout", "--detach", string(base))
	for path, body := range changes {
		target := filepath.Join(root, path)
		if body == "" {
			if err := os.Remove(target); err != nil {
				f.t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			f.t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte(body), 0600); err != nil {
			f.t.Fatal(err)
		}
	}
	f.git(root, "add", "-A")
	f.git(root, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-m", "candidate")
	return ports.GitOID(f.git(root, "rev-parse", "HEAD"))
}

func (f previewFixture) snapshot() string {
	f.t.Helper()
	var state strings.Builder
	for _, path := range []string{f.repo.Root, f.wt.Path} {
		state.WriteString(f.git(path, "status", "--porcelain", "-z", "--untracked-files=all"))
		state.WriteString(f.git(path, "rev-parse", "HEAD"))
		index := f.git(path, "rev-parse", "--path-format=absolute", "--git-path", "index")
		state.WriteString(fileDigest(f.t, index))
	}
	state.WriteString(f.git(f.repo.Root, "show-ref"))
	err := filepath.WalkDir(filepath.Join(string(f.repo.Key), "objects"), func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			state.WriteString(path + fileDigest(f.t, path))
		}
		return err
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return state.String()
}

func fileDigest(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return sha(data)
}

func (f previewFixture) isolated() func(context.Context, MergePreviewInput) MergePreviewResult {
	f.t.Helper()
	tmp := f.t.TempDir()
	f.t.Setenv("TMPDIR", tmp)
	before := f.snapshot()
	return func(ctx context.Context, in MergePreviewInput) MergePreviewResult {
		f.t.Helper()
		got := f.r.PreviewMerge(ctx, f.repo, in)
		if items, err := os.ReadDir(tmp); err != nil || len(items) != 0 || before != f.snapshot() {
			f.t.Fatalf("preview left state behind: %v %v", items, err)
		}
		return got
	}
}

func TestMergePreviewPair(t *testing.T) {
	f := newPreviewFixture(t)
	const odd = "a\nfile"
	base := f.commit(f.wt.Base, map[string]string{odd: "original\n", "a": "1\n2\n3\n4\n5\n", "rename": "rename me\n", "del": "original\n"})
	left := f.commit(base, map[string]string{odd: "left\n", "a": "left\n2\n3\n4\n5\n"})
	right := f.commit(base, map[string]string{odd: "right\n", "a": "1\n2\n3\n4\nright\n"})
	clean := f.commit(base, map[string]string{"other": "ok"})
	auto := f.commit(base, map[string]string{"a": "1\n2\n3\n4\nright\n"})
	rename1 := f.commit(base, map[string]string{"rename": "", "one": "rename me\n"})
	rename2 := f.commit(base, map[string]string{"rename": "", "two": "rename me\n"})
	remove := f.commit(base, map[string]string{"del": ""})
	modify := f.commit(base, map[string]string{"del": "modified\n"})
	file := f.commit(base, map[string]string{"item": "file"})
	dir := f.commit(base, map[string]string{"item/nested": "nested"})
	for _, root := range []string{f.repo.Root, f.wt.Path} {
		if err := os.WriteFile(filepath.Join(root, "dirty"), []byte("pending"), 0600); err != nil {
			t.Fatal(err)
		}
		f.git(root, "add", "dirty")
		if err := os.WriteFile(filepath.Join(root, "dirty"), []byte("unstaged"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	run := f.isolated()
	for _, tc := range []struct {
		left, right                  ports.GitOID
		want                         PreviewStatus
		shared, conflicts, automatic []string
	}{
		{left, clean, PreviewClean, nil, nil, nil},
		{left, auto, PreviewAutomatic, []string{"a"}, nil, []string{"a"}},
		{left, right, PreviewConflict, []string{"a", odd}, []string{odd}, []string{"a"}},
		{rename1, rename2, PreviewConflict, []string{"rename"}, []string{"one", "rename", "two"}, nil},
		{remove, modify, PreviewConflict, []string{"del"}, []string{"del"}, nil},
		{file, dir, PreviewConflict, nil, []string{"item"}, nil},
	} {
		in := previewInput(f.repo, PreviewPair, base, tc.left, tc.right)
		got := run(t.Context(), in)
		if got.Status != tc.want || !got.Complete || !got.PathsComplete || !slices.Equal(got.Shared, tc.shared) || !slices.Equal(got.Automatic, tc.automatic) ||
			(tc.left != file && !slices.Equal(got.Conflicts, tc.conflicts)) || tc.left == file && !slices.Contains(got.Conflicts, "item") {
			t.Errorf("want %+v got %+v", tc, got)
		}
	}
	in := previewInput(f.repo, PreviewPair, base, left, right)
	timeout, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	if got := run(timeout, in); got.Status != PreviewUnavailable || got.Complete {
		t.Fatalf("timeout: %+v", got)
	}
	for _, bad := range []MergePreviewInput{
		previewInput(f.repo, PreviewPair, base, left, right, auto),
		previewInput(f.repo, PreviewPair, base, left),
		previewInput(f.repo, PreviewPair, left, left, right),
		previewInput(f.repo, PreviewPair, base, left, "HEAD"),
		previewInput(f.repo, PreviewPair, base, left, ports.GitOID(strings.Repeat("a", 40))),
	} {
		if got := run(t.Context(), bad); got.Status != PreviewUnavailable || got.Complete {
			t.Fatalf("invalid input: %+v", got)
		}
	}
}

func TestMergePreviewMissingBlob(t *testing.T) {
	f := newPreviewFixture(t)
	base := f.wt.Base
	left := f.commit(base, map[string]string{"left": "only on the left"})
	right := f.commit(base, map[string]string{"right": "only on the right"})
	// A one-sided addition can be copied by OID without reading its data.
	blob := f.git(f.repo.Root, "rev-parse", string(left)+":left")
	if err := os.Remove(filepath.Join(string(f.repo.Key), "objects", blob[:2], blob[2:])); err != nil {
		t.Fatal(err)
	}
	run := f.isolated()
	for _, mode := range []PreviewMode{PreviewPair, PreviewOrdered} {
		got := run(t.Context(), previewInput(f.repo, mode, base, left, right))
		if got.Status != PreviewUnavailable || got.Complete || got.PathsComplete {
			t.Errorf("%s accepted a missing blob: %+v", mode, got)
		}
	}
}

func (f previewFixture) bind(plan MergePreviewInput, products []ports.DependencyProduct) {
	plan.Candidates = slices.Clone(plan.Candidates)
	pins := map[ports.TaskID]ports.DependencyProduct{}
	for _, p := range products {
		pins[p.TaskID] = p
	}
	f.r.PreviewAuthority = func(context.Context, ports.Repository, ports.TaskID) (PreviewBindings, error) {
		return PreviewBindings{Products: pins, Ordered: &plan}, nil
	}
}

func TestMergePreviewOrdered(t *testing.T) {
	f := newPreviewFixture(t)
	base := f.wt.Base
	a := f.commit(base, map[string]string{"a": "a"})
	b := f.commit(base, map[string]string{"b": "b"})
	c := f.commit(a, map[string]string{"c": "c"})
	d := f.commit(base, map[string]string{"d": "d"})
	conflict := f.commit(base, map[string]string{"b": "conflict"})
	run := f.isolated()
	input := func(commits ...ports.GitOID) (MergePreviewInput, []ports.DependencyProduct) {
		in := previewInput(f.repo, PreviewOrdered, base, commits...)
		var deps []ports.DependencyProduct
		for i, id := range commits {
			tree := ports.GitOID(f.git(f.repo.Root, "rev-parse", string(id)+"^{tree}"))
			candidate := PreviewCandidate{Source: "product", Child: fmt.Sprintf("child%d", i), TaskID: ports.TaskID(fmt.Sprintf("task-%032x", i)),
				ProductID: ports.ProductID(fmt.Sprintf("product-%064x", i)), Tree: tree, Commit: id, Generation: 1}
			in.Candidates[i] = candidate
			deps = append(deps, ports.DependencyProduct{TaskID: candidate.TaskID, ChildName: candidate.Child, Generation: candidate.Generation, ProductID: candidate.ProductID, Tree: tree, Commit: id})
		}
		in.Integration = f.wt.Task.ID
		return in, deps
	}
	in, deps := input(a, b, b, c, d)
	f.bind(in, deps)
	got := run(t.Context(), in)
	current, err := f.r.CurrentPreviewInput(t.Context(), f.repo, in)
	if err != nil || got.Stale(current) {
		t.Fatalf("verified ordered binding: %v", err)
	}
	in = *current
	if got.Status != PreviewClean || !got.Complete || got.Steps[0].Status != PreviewCovered || got.Steps[2].Status != PreviewCovered {
		t.Fatalf("ordered: %+v", got)
	}
	// Inspect the private DAG before teardown. A correct tree alone cannot
	// distinguish a two-parent merge from a squash.
	func() {
		g, err := openPreviewGit(t.Context(), f.repo)
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(g.root)
		replay := MergePreviewResult{MergePreviewInput: in}
		if err := replay.prepareSteps(); err != nil {
			t.Fatal(err)
		}
		if err := g.run(&replay); err != nil {
			t.Fatal(err)
		}
		for _, i := range []int{1, 3, 4} {
			step := got.Steps[i]
			record, err := gitText(g.ctx, g.root, g.env, "show", "-s", "--format=%T %P", string(step.Commit))
			if err != nil || record != fmt.Sprintf("%s %s %s", step.Tree, step.Left, step.Right) {
				t.Fatalf("temporary chain at step %d: %q %v", i, record, err)
			}
		}
	}()
	resolved, _ := input(a, b, b, c, d)
	resolved.Resolution = c
	f.bind(resolved, deps)
	after := run(t.Context(), resolved)
	if after.Status != PreviewClean || after.Steps[1].Left != c || after.Steps[3].Status != PreviewCovered || after.Steps[4].Tree != got.Steps[4].Tree {
		t.Fatalf("resolution: %+v", after)
	}
	broken, brokenDeps := input(a, b, b, c, conflict, d)
	f.bind(broken, brokenDeps)
	stop := run(t.Context(), broken)
	if stop.Complete || stop.Status != PreviewConflict || stop.Steps[4].Status != PreviewConflict || stop.Steps[5].Status != PreviewPending || !slices.Equal(stop.Conflicts, []string{"b"}) {
		t.Fatalf("conflict: %+v", stop)
	}
	f.bind(in, deps)
	for _, change := range []func(*MergePreviewInput){
		func(v *MergePreviewInput) { v.Candidates[0].Generation++ },
		func(v *MergePreviewInput) { v.Candidates[0].ProductID = v.Candidates[1].ProductID },
		func(v *MergePreviewInput) { v.Candidates[0].Tree = v.Candidates[1].Tree },
		func(v *MergePreviewInput) { v.Candidates[0].Commit = v.Candidates[1].Commit },
		func(v *MergePreviewInput) { v.Candidates[0], v.Candidates[1] = v.Candidates[1], v.Candidates[0] },
		func(v *MergePreviewInput) { v.Base = a },
		func(v *MergePreviewInput) { v.Repository = "other" },
		func(v *MergePreviewInput) { v.Mode = PreviewPair },
		func(v *MergePreviewInput) { v.Candidates[0].TaskID = v.Candidates[1].TaskID },
		func(v *MergePreviewInput) { v.Algorithm += "new" },
		func(v *MergePreviewInput) { v.Resolution = c },
	} {
		v := in
		v.Candidates = slices.Clone(in.Candidates)
		change(&v)
		if !got.Stale(&v) {
			t.Errorf("failed to expire %+v", v)
		}
	}
	if got.Stale(&in) || !got.Stale(nil) {
		t.Fatal("binding freshness")
	}
	for _, change := range []func(*PreviewCandidate){
		func(v *PreviewCandidate) { v.Tree = in.Candidates[1].Tree },
		func(v *PreviewCandidate) { v.TaskID = "" },
		func(v *PreviewCandidate) { v.ProductID = "" },
		func(v *PreviewCandidate) { v.Commit = "" },
		func(v *PreviewCandidate) { v.Generation = -1 },
	} {
		v := in
		v.Candidates = slices.Clone(in.Candidates)
		change(&v.Candidates[0])
		if bad := run(t.Context(), v); bad.Status != PreviewUnavailable {
			t.Fatalf("invalid product: %+v", bad)
		}
	}

	// Run the real implementation only after checking fixture isolation.
	wt, err := f.r.MergeDependencies(t.Context(), f.wt, base, nil, deps)
	if err != nil {
		t.Fatal(err)
	}
	head := *wt.Head
	temporary := got.Steps[4].Commit
	if _, err := gitText(t.Context(), wt.Path, nil, "cat-file", "-e", string(temporary)); err == nil {
		t.Fatal("virtual head escaped private object storage")
	}
	for _, i := range []int{4, 3, 1} {
		parents := strings.Fields(f.git(wt.Path, "show", "-s", "--format=%P", string(head)))
		tree := f.git(wt.Path, "rev-parse", string(head)+"^{tree}")
		if len(parents) != 2 || parents[1] != string(got.Steps[i].Right) || tree != string(got.Steps[i].Tree) {
			t.Fatalf("step %d: %v %s %+v", i, parents, tree, got.Steps[i])
		}
		if got.Steps[i].Left == "" || got.Steps[i].Commit == "" {
			t.Fatal("missing preview lineage")
		}
		head = ports.GitOID(parents[0])
	}
	if got.Steps[1].Left != base || got.Steps[3].Left != got.Steps[1].Commit || got.Steps[4].Left != got.Steps[3].Commit {
		t.Fatal("broken temporary parent chain")
	}
	if head != base {
		t.Fatal("integration did not start at base")
	}
	f.git(wt.Path, "reset", "--hard", string(c))
	withResolution, err := f.r.MergeDependencies(t.Context(), f.wt, base, &c, deps)
	if err != nil || withResolution.Head == nil || f.git(wt.Path, "rev-parse", string(*withResolution.Head)+"^{tree}") != string(after.Steps[4].Tree) {
		t.Fatalf("resolved integration: %+v %v", withResolution, err)
	}
	f.git(wt.Path, "reset", "--hard", string(base))
	_, err = f.r.MergeDependencies(t.Context(), f.wt, base, nil, brokenDeps)
	var evidence *MergeConflict
	if !errors.As(err, &evidence) || evidence.Commit != conflict || !slices.Equal(evidence.Paths, stop.Conflicts) {
		t.Fatalf("integration conflict: %+v %v", evidence, err)
	}
}

func TestMergePreviewProtocol(t *testing.T) {
	oid := strings.Repeat("a", 40)
	raw := []byte(oid + "\x00path\nname\x00\x001\x00path\nname\x00CONFLICT (contents)\x00message\nnot a file\x00")
	result, err := parseMergeTree(raw, 1)
	if err != nil || !result.conflict || !slices.Equal(result.paths, []string{"path\nname"}) || len(result.messages) != 1 {
		t.Fatalf("%+v %v", result, err)
	}
	for _, invalid := range [][]byte{nil, raw[:len(raw)-1], []byte(oid + "\x00x\x00"), []byte(oid + "\x00\x00-1\x00type\x00text\x00"), []byte(oid + "\x00\x002\x00p\x00")} {
		if _, err := parseMergeTree(invalid, 1); err == nil {
			t.Errorf("accepted %q", invalid)
		}
	}
	for _, code := range []int{0, 2, -1} {
		if _, err := parseMergeTree(raw, code); err == nil {
			t.Errorf("accepted conflict record on exit %d", code)
		}
	}
	f := newPreviewFixture(t)
	if _, err := boundedMergeTree(t.Context(), f.repo.Root, nil, f.wt.Base, f.wt.Base, f.wt.Base, 5); err == nil {
		t.Fatal("truncated output reported clean")
	}
	unknown, err := parseMergeTree([]byte(oid+"\x00\x00"), 1)
	if err != nil || !unknown.conflict {
		t.Fatal("missing paths lost conflict")
	}
	files, err := (previewGit{ctx: t.Context(), root: f.repo.Root}).files(PreviewStep{Base: f.wt.Base, Left: f.wt.Base, Right: f.wt.Base}, unknown)
	if err != nil || files.PathsComplete || len(files.Automatic) > 0 {
		t.Fatalf("incomplete paths %+v %v", files, err)
	}
}

func TestMergePreviewBaseSelection(t *testing.T) {
	f := newPreviewFixture(t)
	base := f.wt.Base
	middle := f.commit(base, map[string]string{"ancestor": "ancestor"})
	left := f.commit(middle, map[string]string{"left": "left"})
	right := f.commit(middle, map[string]string{"right": "right"})
	run := f.isolated()
	pair := run(t.Context(), previewInput(f.repo, PreviewPair, base, left, right))
	ordered := run(t.Context(), previewInput(f.repo, PreviewOrdered, base, left, right))
	if pair.Status != PreviewAutomatic || !slices.Equal(pair.Shared, []string{"ancestor"}) ||
		ordered.Status != PreviewClean || ordered.Steps[1].Base != middle || len(ordered.Shared) != 0 {
		t.Fatalf("pair %+v, ordered %+v", pair, ordered)
	}
}

func TestMergePreviewProductAuthority(t *testing.T) {
	f := newPreviewFixture(t)
	base := f.wt.Base
	a := f.commit(base, map[string]string{"left": "left"})
	b := f.commit(base, map[string]string{"right": "right"})
	product := func(id ports.GitOID, i int) ports.DependencyProduct {
		return ports.DependencyProduct{TaskID: ports.TaskID(fmt.Sprintf("task-%032x", i)), Generation: 2,
			ProductID: ports.ProductID(fmt.Sprintf("product-%064x", i)), Commit: id,
			Tree: ports.GitOID(f.git(f.repo.Root, "rev-parse", string(id)+"^{tree}"))}
	}
	first, second := product(a, 1), product(b, 2)
	candidate := func(p ports.DependencyProduct) PreviewCandidate {
		return PreviewCandidate{Source: "product", TaskID: p.TaskID, Generation: p.Generation, ProductID: p.ProductID, Commit: p.Commit, Tree: p.Tree}
	}
	run := f.isolated()
	for _, mode := range []PreviewMode{PreviewPair, PreviewOrdered} {
		in := previewInput(f.repo, mode, base, a, b)
		in.Candidates = []PreviewCandidate{candidate(first), candidate(second)}
		reject := func(in MergePreviewInput) {
			t.Helper()
			if got := run(t.Context(), in); got.Status != PreviewUnavailable || got.Complete {
				t.Fatalf("accepted unverified binding: %+v", got)
			}
		}
		f.r.PreviewAuthority = nil
		reject(in)
		f.bind(in, []ports.DependencyProduct{first, second})
		if got := run(t.Context(), in); got.Status != PreviewClean {
			t.Fatalf("verified product: %+v", got)
		}
		contradictory := in
		contradictory.Candidates = []PreviewCandidate{candidate(first), candidate(first)}
		contradictory.Candidates[1].Commit, contradictory.Candidates[1].Tree = b, second.Tree
		f.bind(contradictory, []ports.DependencyProduct{first})
		reject(contradictory)
		missing := first
		missing.Commit = ""
		f.bind(in, []ports.DependencyProduct{missing, second})
		reject(in)
		stale := first
		stale.Generation++
		stale.Commit, stale.Tree = b, second.Tree
		f.bind(in, []ports.DependencyProduct{stale, second})
		reject(in)
		if mode == PreviewOrdered {
			f.bind(in, []ports.DependencyProduct{first, second})
			in.Resolution = b
			reject(in)
		}
	}
}

func TestMergePreviewPolicy(t *testing.T) {
	f := newPreviewFixture(t)
	base := f.wt.Base
	left := f.commit(base, map[string]string{"same": "left"})
	right := f.commit(base, map[string]string{"same": "right"})
	pair := previewInput(f.repo, PreviewPair, base, left, right)
	ordered := previewInput(f.repo, PreviewOrdered, base, left, right)
	ordered.Integration = f.wt.Task.ID
	run := f.isolated()
	beforePair, beforeOrdered := run(t.Context(), pair), run(t.Context(), ordered)
	if beforePair.Status != PreviewConflict || beforeOrdered.Status != PreviewConflict {
		t.Fatal("default strategy did not conflict")
	}
	stale := func(result MergePreviewResult) {
		t.Helper()
		current, _ := f.r.CurrentPreviewInput(t.Context(), f.repo, result.MergePreviewInput)
		if !result.Stale(current) {
			t.Fatalf("previous policy remained valid for %s", result.Mode)
		}
	}
	f.git(f.repo.Root, "config", "merge.renames", "false")
	stale(beforePair)
	stale(beforeOrdered)
	refreshed := run(t.Context(), ordered)
	for _, in := range []MergePreviewInput{pair, ordered} {
		if current := run(t.Context(), in); current.Status != PreviewConflict || current.Policy == beforePair.Policy {
			t.Fatalf("policy not refreshed: %+v", current)
		}
	}
	branch := "branch." + ports.TaskBranch(ordered.Integration) + ".mergeOptions"
	for _, tc := range []struct{ key, value string }{{branch, "-Xours"}, {branch, "-Xtheirs"}, {"merge.verifySignatures", "true"}} {
		f.git(f.repo.Root, "config", tc.key, tc.value)
		config := filepath.Join(string(f.repo.Key), "config")
		digest := fileDigest(t, config)
		got := run(t.Context(), ordered)
		if got.Status != PreviewUnavailable || got.Complete || digest != fileDigest(t, config) {
			t.Fatalf("unsupported %s: %+v", tc.value, got)
		}
		stale(refreshed)
		f.git(f.repo.Root, "config", "--unset", tc.key)
	}
	ordered.Integration = ""
	if got := run(t.Context(), ordered); got.Status != PreviewUnavailable {
		t.Fatal("unknown branch accepted")
	}
}

func TestPreviewAttributePolicy(t *testing.T) {
	f := newPreviewFixture(t)
	left := f.commit(f.wt.Base, map[string]string{"shared": "left\n"})
	right := f.commit(f.wt.Base, map[string]string{"shared": "right\n"})
	for _, external := range []bool{false, true} {
		path := filepath.Join(string(f.repo.Key), "info", "attributes")
		if external {
			path = filepath.Join(t.TempDir(), "attributes")
			f.git(f.repo.Root, "config", "core.attributesFile", path)
		}
		write := func(rule string) {
			t.Helper()
			if err := os.WriteFile(path, []byte("shared "+rule+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		for _, mode := range []PreviewMode{PreviewPair, PreviewOrdered} {
			write("merge=union")
			in := previewInput(f.repo, mode, f.wt.Base, left, right)
			before := f.r.PreviewMerge(t.Context(), f.repo, in)
			if before.Status != PreviewAutomatic {
				t.Fatalf("union %s %+v", mode, before)
			}
			write("-merge")
			current, err := f.r.CurrentPreviewInput(t.Context(), f.repo, in)
			if err != nil || !before.Stale(current) {
				t.Fatalf("unchanged policy %s %v", mode, err)
			}
			if after := f.r.PreviewMerge(t.Context(), f.repo, in); after.Status != PreviewConflict {
				t.Fatalf("binary %s %+v", mode, after)
			}
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMergePreviewMissingIntermediateBase(t *testing.T) {
	f := newPreviewFixture(t)
	base := f.wt.Base
	middle := f.commit(base, map[string]string{"gone": "intermediate only"})
	left := f.commit(middle, map[string]string{"gone": "", "left": "a"})
	right := f.commit(middle, map[string]string{"gone": "", "right": "b"})
	tail := f.commit(base, map[string]string{"tail": "tail"})
	in := previewInput(f.repo, PreviewOrdered, base, left, right, tail)
	blob := f.git(f.repo.Root, "rev-parse", string(middle)+":gone")
	if err := os.Remove(filepath.Join(string(f.repo.Key), "objects", blob[:2], blob[2:])); err != nil {
		t.Fatal(err)
	}
	run := f.isolated()
	for _, resolution := range []ports.GitOID{"", left} {
		in.Resolution = resolution
		f.bind(in, nil)
		got := run(t.Context(), in)
		if got.Status != PreviewUnavailable || got.Complete || got.PathsComplete || len(got.Steps) != 3 ||
			got.Steps[1].Base != middle || got.Steps[1].Status != PreviewUnavailable || got.Steps[2].Status != PreviewPending {
			t.Fatalf("missing merge base snapshot: %+v", got)
		}
		if resolution == "" && (got.Steps[0].Status != PreviewClean || got.Steps[0].Commit == "") ||
			resolution != "" && got.Steps[0].Status != PreviewCovered {
			t.Fatalf("prefix lost: %+v", got)
		}
	}
}

func TestCachedPreviewCleanupFailure(t *testing.T) {
	f := newPreviewFixture(t)
	in := previewInput(f.repo, PreviewPair, f.wt.Base, f.wt.Base, f.wt.Base)
	g, err := openPreviewGit(t.Context(), f.repo)
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(g.root)
	if _, _, err := g.verifyInputs(in); err != nil {
		t.Fatal(err)
	}
	// RemoveAll rejects a final dot, even though Git can read the directory.
	g.root += string(os.PathSeparator) + "."
	var cleanup *os.PathError
	if err := g.checkSnapshots(in, nil); !errors.As(err, &cleanup) || cleanup.Op != "RemoveAll" {
		t.Fatalf("cleanup failure lost: %v", err)
	}
}
