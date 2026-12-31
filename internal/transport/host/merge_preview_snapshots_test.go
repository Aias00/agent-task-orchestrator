package host

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
)

func TestOrderedCacheIntermediateBase(t *testing.T) {
	root := t.TempDir()
	doc := func(args ...string) ports.GitOID {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = root
		cmd.Env = []string{"PATH=/usr/bin:/bin", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=Fixture", "GIT_AUTHOR_EMAIL=fixture@example.invalid", "GIT_COMMITTER_NAME=Fixture", "GIT_COMMITTER_EMAIL=fixture@example.invalid"}
		data, err := cmd.Output()
		if err != nil {
			t.Fatalf("fixture git %q: %v", args, err)
		}
		return ports.GitOID(strings.TrimSpace(string(data)))
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	doc("init", "--object-format=sha1")
	commit := func(path string) ports.GitOID {
		t.Helper()
		must(os.WriteFile(filepath.Join(root, path), []byte(path), 0600))
		doc("add", "-A")
		doc("commit", "-m", path)
		return doc("rev-parse", "HEAD")
	}
	base, middle := commit("base"), commit("gone")
	must(os.Remove(filepath.Join(root, "gone")))
	left := commit("left")
	doc("checkout", "--detach", string(middle))
	must(os.Remove(filepath.Join(root, "gone")))
	right := commit("right")
	repo, err := (contract.Codec{Exec: platform.Executor{}, ATOHome: t.TempDir()}).ResolveRepository(t.Context(), root)
	must(err)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	q := LocalQueries{Git: &gitops.Repository{}, Layout: Layout{StateRoot: t.TempDir()}}
	id := ports.TaskID("task-0123456789abcdef0123456789abcdef")
	for _, choice := range []struct {
		name       string
		resolution ports.GitOID
	}{{"initial", ""}, {"accepted_resolution", left}} {
		t.Run(choice.name, func(t *testing.T) {
			in := gitops.MergePreviewInput{Integration: id, Algorithm: gitops.PreviewAlgorithm, Repository: repo.Key, Mode: gitops.PreviewOrdered, Base: base, Resolution: choice.resolution,
				Candidates: []gitops.PreviewCandidate{{Source: "explicit", Commit: left}, {Source: "explicit", Commit: right}}}
			pins := map[ports.TaskID]ports.DependencyProduct{}
			for i, candidate := range in.Candidates {
				task := ports.TaskID(fmt.Sprintf("task-%032d", i+1))
				product := ports.ProductID(fmt.Sprintf("product-%064d", i+1))
				tree := doc("rev-parse", string(candidate.Commit)+"^{tree}")
				name := fmt.Sprintf("child%d", i)
				in.Candidates[i] = gitops.PreviewCandidate{Source: "product", Child: name, TaskID: task, ProductID: product, Commit: candidate.Commit, Tree: tree}
				pins[task] = ports.DependencyProduct{TaskID: task, ProductID: product, Commit: candidate.Commit, Tree: tree, ChildName: name}
			}
			binding := ports.TaskBinding{ID: id, Repository: repo}
			plan := previewPlan{target: id, repo: repo, input: in, bindings: gitops.PreviewBindings{Ordered: &in, Products: pins}}
			check := func(cached, stale bool) {
				t.Helper()
				view, err := q.runPreview(t.Context(), binding, ports.MergePreviewQuery{Mode: string(in.Mode), Cached: cached}, func(bool) (previewPlan, error) { return plan, nil })
				if err != nil {
					t.Fatal(err)
				}
				body := view.Document
				if stale {
					if !bytes.Contains(body, []byte(`"stale":true`)) || !bytes.Contains(body, []byte(`"status":"unavailable"`)) || bytes.Contains(body, []byte("gone")) || bytes.Contains(body, []byte("steps")) || bytes.Contains(body, []byte("candidates")) {
						t.Fatalf("published stale preview %s", body)
					}
				} else if !bytes.Contains(body, []byte(`"stale":false`)) || !bytes.Contains(body, []byte(`"shared_files":["gone"]`)) || !bytes.Contains(body, []byte(middle)) {
					t.Fatalf("lost verified report %s", body)
				}
				if dirs, err := os.ReadDir(tmp); err != nil || len(dirs) != 0 {
					t.Fatalf("left temporary objects: %v %v", dirs, err)
				}
			}
			check(false, false)
			check(true, false)
			for _, object := range []string{":gone", "^{tree}", ""} {
				oid := doc("rev-parse", string(middle)+object)
				path := filepath.Join(string(repo.Key), "objects", string(oid[:2]), string(oid[2:]))
				saved := filepath.Join(root, "removed")
				must(os.Rename(path, saved))
				check(true, true)
				must(os.Rename(saved, path))
			}
			// A failed new read replaces the previous success, without
			// losing the proven prefix, even after objects become readable.
			blob := doc("rev-parse", string(middle)+":gone")
			object := filepath.Join(string(repo.Key), "objects", string(blob[:2]), string(blob[2:]))
			saved := filepath.Join(root, "saved")
			must(os.Rename(object, saved))
			view, err := q.runPreview(t.Context(), binding, ports.MergePreviewQuery{Mode: string(in.Mode)}, func(bool) (previewPlan, error) { return plan, nil })
			must(err)
			if !bytes.Contains(view.Document, []byte(`"status":"unavailable"`)) {
				t.Fatal("missing failure")
			}
			must(os.Rename(saved, object))
			view, err = q.runPreview(t.Context(), binding, ports.MergePreviewQuery{Mode: string(in.Mode), Cached: true}, func(bool) (previewPlan, error) { return plan, nil })
			must(err)
			if !bytes.Contains(view.Document, []byte(`"status":"unavailable"`)) || !bytes.Contains(view.Document, []byte(`"steps"`)) || !bytes.Contains(view.Document, []byte(`"stale":false`)) {
				t.Fatalf("did not retain latest failure: %s", view.Document)
			}
		})
	}
}
