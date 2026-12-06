package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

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

func TestBundleTransferPreservesBinding(t *testing.T) {
	if os.Getenv("ATO_INTEGRATION_GIT") != "1" {
		t.Skip("set ATO_INTEGRATION_GIT=1 to enable isolated Git fixtures")
	}
	for _, pythonBinding := range []bool{false, true} {
		name := "go"
		if pythonBinding {
			name = "python"
		}
		t.Run(name, func(t *testing.T) {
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
			binding := ports.BundleBinding{ParentID: parentID, ChildName: "edge-a", TaskID: "task-00000000000000000000000000000002",
				Generation: 0, RunID: &run, InputSHA: sha, ProductID: &product}
			if pythonBinding {
				ctx = withBundleScope(ctx, ports.ParentSnapshot{Task: ports.TaskBinding{ID: parentID, Repository: source},
					Definition: ports.ParentDefinition{Digest: contract.SHA256([]byte("parent"))}})
			}
			exporter := Bundles{Directory: filepath.Join(root, "exports"), Locks: platform.Locks{}}
			importer := Bundles{Directory: filepath.Join(root, "imports"), Locks: platform.Locks{}}
			bundle, err := exporter.ExportBundle(ctx, source, ports.BundleManifest{Binding: binding, Base: base, Commit: commit, Tree: tree})
			if err != nil {
				t.Fatalf("export gen=%d run=%s: %v", binding.Generation, run, err)
			}
			var reformatted bytes.Buffer
			if err := json.Indent(&reformatted, bundle.Document, "", "  "); err != nil {
				t.Fatal(err)
			}
			// The controller stores the manifest as JSONB and returns the same
			// object with different bytes.
			bundle.Document = reformatted.Bytes()
			sourceStatus, err := exporter.CheckBundle(ctx, source, bundle, true)
			if err != nil || !sourceStatus.Published {
				t.Fatalf("source status: %+v, %v", sourceStatus, err)
			}
			chunk, err := exporter.ReadBundle(ctx, bundle, 0)
			if err != nil || chunk.NextOffset != nil {
				t.Fatalf("fixture bundle did not fit in one chunk: %v", err)
			}
			if _, err := importer.ReceiveBundle(ctx, bundle, chunk); err != nil {
				t.Fatal(err)
			}
			published, err := importer.PublishBundle(ctx, dest, bundle)
			if err != nil || !published.Published {
				t.Fatalf("publish: %+v, %v", published, err)
			}
			replay, err := importer.CheckBundle(ctx, dest, bundle, false)
			if err != nil || !replay.Published {
				t.Fatalf("destination status: %+v, %v", replay, err)
			}
			if got := git(dest.Root, "show", string(commit)+":edge-a.txt"); got != "edge-a" {
				t.Fatalf("imported content = %q", got)
			}
			bundle.Binding.Generation++
			if _, err := importer.CheckBundle(ctx, dest, bundle, false); errorCode(err) != ports.ErrInvalidEvidence {
				t.Fatalf("wrong generation accepted: %v", err)
			}
		})
	}
}
