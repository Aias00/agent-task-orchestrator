package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestBundleDoesNotDiscoverAncestorRepository(t *testing.T) {
	root := t.TempDir()
	if _, err := bundleGitText(t.Context(), root, "init", "-q"); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(root, "unavailable")
	if err := os.Mkdir(nested, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := bundleGitText(t.Context(), nested, "rev-parse", "--git-dir"); err == nil {
		t.Fatal("Git selected the ancestor of an unavailable checkout")
	}
}

func TestBundleGitOutputLimit(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	out := &cappedOutput{limit: 3, cancel: cancel}
	if n, err := out.Write([]byte("abc")); n != 3 || err != nil || ctx.Err() != nil {
		t.Fatalf("exact limit: bytes=%d, write=%v, context=%v", n, err, ctx.Err())
	}
	if n, err := out.Write([]byte("d")); n != 0 || !errors.Is(err, errOutputLimit) || ctx.Err() != context.Canceled {
		t.Fatalf("overflow: bytes=%d, write=%v, context=%v", n, err, ctx.Err())
	}
	if got, err := bundleGit(t.Context(), t.TempDir(), nil, 3, "version"); got != nil || !errors.Is(err, errOutputLimit) {
		t.Fatalf("Git stdout overflow returned %q, %v", got, err)
	}
}

func TestBaselineGoBundleTransferPreservesBinding(t *testing.T) {
	if os.Getenv("ATO_INTEGRATION_GIT") != "1" {
		t.Skip("set ATO_INTEGRATION_GIT=1 to enable isolated Git fixtures")
	}
	ctx := t.Context()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("ATO_HOME", filepath.Join(root, "ato"))
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex"))
	source := ports.Repository{Alias: "demo", Root: filepath.Join(root, "source"), Key: ports.RepoKey(filepath.Join(root, "source", ".git"))}
	dest := ports.Repository{Alias: "demo", Root: filepath.Join(root, "dest"), Key: ports.RepoKey(filepath.Join(root, "dest", ".git"))}
	git := func(dir string, args ...string) string {
		t.Helper()
		out, err := bundleGitText(ctx, dir, append([]string{"-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid"}, args...)...)
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return out
	}
	git(root, "init", source.Root)
	git(source.Root, "commit", "--allow-empty", "-m", "base")
	base := ports.GitOID(git(source.Root, "rev-parse", "HEAD"))
	if err := os.CopyFS(dest.Root, os.DirFS(source.Root)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source.Root, "edge-a.txt"), []byte("edge-a\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git(source.Root, "add", "edge-a.txt")
	git(source.Root, "commit", "-m", "synthetic product")
	commit := ports.GitOID(git(source.Root, "rev-parse", "HEAD"))
	tree := ports.GitOID(git(source.Root, "rev-parse", "HEAD^{tree}"))
	parentID := ports.TaskID("task-00000000000000000000000000000001")
	run := ports.RunID("run-00000000000000000000000000000001")
	sha := contract.SHA256([]byte("input"))
	product := ports.ProductID("product-" + sha)
	sourceNode := ports.NodeID("source")
	parentTask := ports.ParentSnapshot{Task: ports.TaskBinding{ID: parentID, Repository: source},
		Definition: ports.ParentDefinition{Digest: contract.SHA256([]byte("parent")), Spec: ports.FrozenSpec{Base: base},
			Integration: &sourceNode, Children: []ports.ChildDefinition{{Name: "edge-a", Execution: &sourceNode}}}}
	for _, sourceName := range []string{"edge-a", IntegrationSource} {
		t.Run(sourceName, func(t *testing.T) {
			snapshot := parentTask
			taskID := ports.TaskID("task-00000000000000000000000000000002")
			binding := ports.BundleBinding{ParentID: parentID, ChildName: "edge-a", TaskID: taskID,
				RunID: &run, InputSHA: sha, ProductID: &product}
			ex := ports.ChildExecution{Child: ports.ChildSnapshot{Task: ports.TaskBinding{ID: taskID, Kind: ports.FinalTask}}}
			if sourceName == IntegrationSource {
				ex.Manifest, err = parent.ReadManifest(bundleTestDocument(t, map[string]any{
					"base_commit": commit, "input_tree": tree, "dependencies": []any{},
				}))
				if err != nil {
					t.Fatal(err)
				}
				binding.ChildName, binding.RunID, binding.ProductID, binding.InputSHA = parent.Final, nil, nil, ex.Manifest.Digest
			}
			exporter := Bundles{Directory: filepath.Join(root, "exports"), Locks: platform.Locks{}}
			importer := Bundles{Directory: filepath.Join(root, "imports"), Locks: platform.Locks{}}
			scope := withBundleScope(ctx, snapshot)
			request := ports.BundleManifest{Binding: binding, Base: base, Commit: commit, Tree: tree}
			bundle, err := exporter.ExportBundle(scope, source, request)
			if err != nil {
				t.Fatal(err)
			}
			// Pin the v2.10.1 Go format independently of the current parser.
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(bundle.Document, &fields); err != nil {
				t.Fatal(err)
			}
			want := bundleTestDocument(t, map[string]any{"parent_task_id": parentID, "parent_spec_sha256": snapshot.Definition.Digest,
				"repo": source.Alias, "name": binding.ChildName, "task_id": taskID, "generation": binding.Generation,
				"run_id": binding.RunID, "input_sha256": binding.InputSHA, "product_id": binding.ProductID})
			if !bytes.Equal(fields["binding"], want) {
				t.Fatalf("baseline Go binding: got %s, want %s", fields["binding"], want)
			}
			if retained, err := exporter.ExportBundle(scope, source, request); err != nil || retained.ID != bundle.ID {
				t.Fatalf("reopen retained export: %+v, %v", retained, err)
			}
			if sourceName == IntegrationSource {
				ex.Manifest, err = parent.EncodeManifest(ex.Manifest, &bundle)
			} else {
				wrapped := parent.BundleDocument(bundle)
				artifact := ports.DependencyProduct{ChildName: sourceName, TaskID: taskID, RunID: run, ProductID: product, Commit: commit, Tree: tree, Bundle: &bundle}
				snapshot.Children = []ports.ChildSnapshot{{State: "passed", Task: ports.TaskBinding{ID: taskID, ChildName: sourceName},
					RunID: &run, Artifact: &artifact, Manifest: &ports.IntegrationManifest{Digest: sha},
					Document: bundleTestDocument(t, map[string]any{"artifact": map[string]any{"bundle": wrapped}})}}
				ex.Manifest, err = parent.ReadManifest(bundleTestDocument(t, map[string]any{"dependencies": []map[string]any{{
					"node": sourceName, "task_id": taskID, "run_id": run, "generation": binding.Generation,
					"product_id": product, "commit": commit, "tree": tree, "bundle": wrapped,
				}}}))
			}
			if err != nil {
				t.Fatal(err)
			}
			admitted, site, err := expectedBundle(snapshot, ex, sourceName)
			if err != nil || site != sourceNode || admitted.ID != bundle.ID {
				t.Fatalf("baseline Go bundle admission: %+v, %s, %v", admitted, site, err)
			}
			var reformatted bytes.Buffer
			if err := json.Indent(&reformatted, admitted.Document, "", "  "); err != nil {
				t.Fatal(err)
			}
			// PostgreSQL JSONB may change the document's formatting.
			admitted.Document = reformatted.Bytes()
			chunk, err := exporter.ReadBundle(ctx, *admitted, 0)
			if err != nil || chunk.NextOffset != nil {
				t.Fatalf("read retained Go bundle: %+v, %v", chunk.NextOffset, err)
			}
			if _, err := importer.ReceiveBundle(ctx, *admitted, chunk); err != nil {
				t.Fatal(err)
			}
			published, err := importer.PublishBundle(ctx, dest, *admitted)
			if err != nil || !published.Published {
				t.Fatalf("publish: %+v, %v", published, err)
			}
			admitted, _, err = expectedBundle(snapshot, ex, sourceName)
			if err != nil {
				t.Fatal(err)
			}
			replay, err := importer.CheckBundle(ctx, dest, *admitted, false)
			if err != nil || !replay.Published {
				t.Fatalf("readmit transferred bundle: %+v, %v", replay, err)
			}
			for _, change := range []func(*ports.ParentSnapshot){
				func(p *ports.ParentSnapshot) { p.Definition.Digest = contract.SHA256([]byte("different parent")) },
				func(p *ports.ParentSnapshot) { p.Task.Repository.Alias = "different-repo" },
			} {
				wrong := snapshot
				change(&wrong)
				if _, _, err := expectedBundle(wrong, ex, sourceName); errorCode(err) != ports.ErrInvalidEvidence {
					t.Fatalf("wrong parent binding accepted: %v", err)
				}
			}
			admitted.Binding.Generation++
			if _, err := importer.CheckBundle(ctx, dest, *admitted, false); errorCode(err) != ports.ErrInvalidEvidence {
				t.Fatalf("wrong generation accepted: %v", err)
			}
		})
	}
	if got := git(dest.Root, "show", string(commit)+":edge-a.txt"); got != "edge-a" {
		t.Fatalf("imported content = %q", got)
	}
}

func bundleTestDocument(t *testing.T, fields map[string]any) ports.JSONDocument {
	t.Helper()
	doc, err := contract.Encode(fields)
	if err != nil {
		t.Fatal(err)
	}
	return doc
}
