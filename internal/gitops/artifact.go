package gitops

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

const artifactLimit = 4 * 1024 * 1024
const artifactChunk = 192 * 1024

type ArtifactEvidence struct {
	Node            ports.NodeID
	LogicalTask     ports.TaskID
	RecordedProduct ports.ProductID
	Acceptance      ports.JSONDocument
}

func exclusions(links []string) []string {
	distinct := map[string]bool{}
	for _, link := range links {
		distinct[link] = true
	}
	return append([]string{".codex/tasks"}, sortedKeys(distinct)...)
}

func pathArgs(paths []string) []string {
	args := []string{"--", "."}
	for _, path := range paths {
		args = append(args, ":(exclude,literal)"+path)
	}
	return args
}

func (r *Repository) ExportArtifact(ctx context.Context, wt ports.Worktree, p ports.Product) (ports.ArtifactManifest, error) {
	evidence := ArtifactEvidence{}
	if r.ResolveArtifactEvidence != nil {
		var err error
		evidence, err = r.ResolveArtifactEvidence(ctx, wt, p)
		if err != nil {
			return ports.ArtifactManifest{}, err
		}
	} else if wt.Task.Node != nil {
		return ports.ArtifactManifest{}, failure(ports.ErrInvalidEvidence, "node artifact evidence resolver is unavailable")
	}
	return r.ExportArtifactWithEvidence(ctx, wt, p, evidence)
}

// ExportArtifactWithEvidence consumes the task owner's already-authorized idle
// snapshot and firsthand acceptance projection. It does not authorize a caller.
func (r *Repository) ExportArtifactWithEvidence(ctx context.Context, wt ports.Worktree, p ports.Product, e ArtifactEvidence) (ports.ArtifactManifest, error) {
	var manifest ports.ArtifactManifest
	verified, err := r.Verify(ctx, wt)
	if err != nil {
		return manifest, err
	}
	spec, err := r.policy(ctx, wt)
	if err != nil {
		return manifest, err
	}
	if wt.Task.Node != nil && e.Node != wt.Task.Node.Node {
		return manifest, failure(ports.ErrBindingChanged, "artifact node differs from frozen placement")
	}
	if p.Base != wt.Base || p.Run.Task.ID != wt.Task.ID || p.Branch != wt.Ref {
		return manifest, failure(ports.ErrBindingChanged, "artifact product does not bind the worktree")
	}
	before, err := r.Snapshot(ctx, wt)
	if err != nil {
		return manifest, err
	}
	if before.ID != p.ID {
		return manifest, failure(ports.ErrProductChanged, "artifact product changed")
	}
	env, err := checkoutEnv(ctx, wt.Path)
	if err != nil {
		return manifest, err
	}
	paths := exclusions(spec.SharedEnvironmentLinks)
	pathspec := pathArgs(paths)
	args := []string{"diff", "--binary", "--full-index", "--no-ext-diff", "--no-textconv", "--no-renames", "--no-color"}
	var target ports.GitOID
	if spec.Contract.CommitOnCompletion {
		raw, err := r.publicationRaw(ctx, wt, spec.SharedEnvironmentLinks, true, nil)
		if err != nil {
			return manifest, err
		}
		if raw.id != before.ID {
			return manifest, failure(ports.ErrProductChanged, "artifact raw product changed")
		}
		target, err = writeTree(ctx, wt.Path, raw.env, raw.entries)
		if err != nil {
			return manifest, err
		}
		args = append(args, string(wt.Base), string(target))
	} else {
		tmp, err := os.MkdirTemp("", "ato-export-")
		if err != nil {
			return manifest, err
		}
		defer os.RemoveAll(tmp)
		env = append(env, "GIT_INDEX_FILE="+filepath.Join(tmp, "index"))
		if _, err = git(ctx, wt.Path, env, nil, "read-tree", string(wt.Base)); err != nil {
			return manifest, err
		}
		if _, err = git(ctx, wt.Path, env, nil, append([]string{"add", "-A"}, pathspec...)...); err != nil {
			return manifest, err
		}
		oid, err := gitText(ctx, wt.Path, env, "write-tree")
		if err != nil {
			return manifest, err
		}
		target = ports.GitOID(oid)
		args = append(args, "--cached", string(wt.Base))
	}
	patch, _, err := gitLimit(ctx, wt.Path, env, nil, artifactLimit+1, append(args, pathspec...)...)
	if len(patch) > artifactLimit {
		return manifest, failure(ports.ErrArtifactTooLarge, "binary Git patch exceeds 4 MiB")
	}
	if err != nil {
		return manifest, err
	}
	after, err := r.Snapshot(ctx, wt)
	if err != nil {
		return manifest, err
	}
	verifyAfter, err := r.Verify(ctx, wt)
	if err != nil {
		return manifest, err
	}
	if after.ID != before.ID || *verifyAfter.Head != *verified.Head {
		return manifest, failure(ports.ErrProductChanged, "worktree changed while exporting")
	}
	recordedMatches := e.RecordedProduct == p.ID
	var acceptance any = map[string]any{"disposition": "not_recorded", "criteria": []any{}}
	if recordedMatches {
		if len(e.Acceptance) == 0 {
			return manifest, failure(ports.ErrInvalidEvidence, "recorded product acceptance view is unavailable")
		}
		if r.CanonicalJSON == nil {
			return manifest, failure(ports.ErrInvalidEvidence, "shared acceptance canonicalizer is unavailable")
		}
		encoded, err := r.CanonicalJSON(e.Acceptance)
		if err != nil {
			return manifest, err
		}
		if len(encoded) == 0 || encoded[0] != '{' || len(encoded) > 65536 || !json.Valid(encoded) {
			return manifest, failure(ports.ErrInvalidEvidence, "artifact acceptance is not a bounded JSON object")
		}
		acceptance = json.RawMessage(encoded)
	}
	var recorded any
	if e.RecordedProduct != "" {
		recorded = e.RecordedProduct
	}
	var run any
	if p.Run.RunID != "" {
		run = p.Run.RunID
	}
	logical := e.LogicalTask
	if logical == "" {
		logical = wt.Task.ID
	}
	digest := sha(patch)
	raw, err := canonical(map[string]any{
		"format": "ato-git-patch-v1", "task_id": logical, "node_id": e.Node, "repo": wt.Task.Repository.Alias,
		"local_task_id": taskID(wt.Task), "base_commit": wt.Base, "source_commit": *verified.Head, "target_tree": target,
		"spec_sha256": spec.Digest, "product_id": p.ID, "recorded_product_id": recorded, "recorded_product_matches": recordedMatches,
		"fingerprint": strings.TrimPrefix(string(p.ID), "product-"), "run_id": run, "patch_sha256": digest, "patch_bytes": len(patch),
		"excluded": paths, "acceptance": acceptance,
	})
	if err != nil {
		return manifest, err
	}
	if len(raw) > 65536 {
		return manifest, failure(ports.ErrInvalidEvidence, "artifact manifest exceeds its read limit")
	}
	manifest = ports.ArtifactManifest{ID: ports.SHA256(sha(raw)), Task: logical, Product: p.ID, Base: wt.Base, Bytes: int64(len(patch)), PatchSHA: ports.SHA256(digest), Document: raw}
	dir, err := r.artifactDirectory(logical, true)
	if err != nil {
		return manifest, err
	}
	stem := filepath.Join(dir, string(manifest.ID))
	if err = writeAtomic(stem+".patch", patch); err != nil {
		return manifest, err
	}
	if err = writeAtomic(stem+".json", raw); err != nil {
		return manifest, err
	}
	fd, err := os.Open(dir)
	if err != nil {
		return manifest, err
	}
	return manifest, errors.Join(fd.Sync(), fd.Close())
}

func (r *Repository) artifactDirectory(id ports.TaskID, create bool) (string, error) {
	if !taskPattern.MatchString(string(id)) {
		return "", failure(ports.ErrInvalidID, "invalid artifact task ID")
	}
	if !filepath.IsAbs(r.ArtifactsDir) {
		return "", failure(ports.ErrBindingChanged, "artifact directory must be an absolute host path")
	}
	path := filepath.Join(r.ArtifactsDir, string(id))
	if create {
		if err := privateDir(r.ArtifactsDir); err != nil {
			return "", err
		}
		if err := privateDir(path); err != nil {
			return "", err
		}
	} else {
		actual, err := filepath.EvalSymlinks(path)
		if err != nil || actual != path {
			return "", failure(ports.ErrNotFound, "artifact directory is unavailable")
		}
	}
	return path, nil
}

func writeAtomic(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".ato-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func (r *Repository) ReadArtifact(ctx context.Context, q ports.ArtifactReadRequest) (ports.ArtifactChunk, error) {
	var out ports.ArtifactChunk
	if err := ctx.Err(); err != nil {
		return out, err
	}
	if !digestPattern.MatchString(string(q.ArtifactID)) || q.Offset < 0 || q.Offset > artifactLimit {
		return out, failure(ports.ErrUsage, "invalid artifact ID or offset")
	}
	dir, err := r.artifactDirectory(q.TaskID, false)
	if err != nil {
		return out, err
	}
	stem := filepath.Join(dir, string(q.ArtifactID))
	raw, err := readRegular(stem+".json", 65536)
	if errors.Is(err, os.ErrNotExist) {
		return out, failure(ports.ErrNotFound, "artifact manifest not found")
	}
	if err != nil {
		return out, err
	}
	var manifest struct {
		Format  string          `json:"format"`
		Task    ports.TaskID    `json:"task_id"`
		Product ports.ProductID `json:"product_id"`
		Base    ports.GitOID    `json:"base_commit"`
		Size    *int64          `json:"patch_bytes"`
		SHA     ports.SHA256    `json:"patch_sha256"`
	}
	if sha(raw) != string(q.ArtifactID) || json.Unmarshal(raw, &manifest) != nil || manifest.Format != "ato-git-patch-v1" || manifest.Task != q.TaskID ||
		manifest.Size == nil || *manifest.Size < 0 || *manifest.Size > artifactLimit || !digestPattern.MatchString(string(manifest.SHA)) {
		return out, failure(ports.ErrInvalidEvidence, "artifact manifest does not match its identity")
	}
	size := *manifest.Size
	if q.Offset > size {
		return out, failure(ports.ErrUsage, "artifact offset exceeds length")
	}
	patch, err := readRegular(stem+".patch", artifactLimit)
	if errors.Is(err, os.ErrNotExist) {
		return out, failure(ports.ErrNotFound, "artifact patch not found")
	}
	if err != nil {
		return out, err
	}
	if int64(len(patch)) != size || sha(patch) != string(manifest.SHA) {
		return out, failure(ports.ErrInvalidEvidence, "artifact patch does not match the manifest")
	}
	out.Manifest = ports.ArtifactManifest{ID: q.ArtifactID, Task: manifest.Task, Product: manifest.Product, Base: manifest.Base, Bytes: size, PatchSHA: manifest.SHA, Document: raw}
	end := min(q.Offset+artifactChunk, size)
	out.Offset = q.Offset
	out.Data = append([]byte{}, patch[q.Offset:end]...)
	out.ChunkSHA = ports.SHA256(sha(out.Data))
	if end < size {
		out.NextOffset = &end
	}
	return out, nil
}
