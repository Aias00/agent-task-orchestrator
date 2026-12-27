package gitops

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestClusterArtifactRechecksSameInodeAndLength(t *testing.T) {
	tmp := t.TempDir()
	if base := os.Getenv("GOTMPDIR"); base != "" {
		var err error
		tmp, err = os.MkdirTemp(base, "artifact-witness-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(tmp) })
	}
	root, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatal(err)
	}
	r := &Repository{ArtifactsDir: filepath.Join(root, "artifacts")}
	task := ports.TaskID("task-00000000000000000000000000000001")
	dir, err := r.artifactDirectory(task, true)
	if err != nil {
		t.Fatal(err)
	}
	patch := append(bytes.Repeat([]byte("x"), artifactChunk), []byte("end")...)
	manifest, err := json.Marshal(map[string]any{"format": "ato-git-patch-v1", "task_id": task,
		"patch_bytes": len(patch), "patch_sha256": contract.SHA256(patch)})
	if err != nil {
		t.Fatal(err)
	}
	id := contract.SHA256(manifest)
	path := filepath.Join(dir, string(id)+".patch")
	for file, data := range map[string][]byte{path: patch, filepath.Join(dir, string(id)+".json"): manifest} {
		if err := os.WriteFile(file, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	req := ports.ArtifactReadRequest{TaskID: task, ArtifactID: id}
	first, err := r.ReadArtifact(t.Context(), req)
	if err != nil || first.NextOffset == nil || *first.NextOffset != artifactChunk ||
		!bytes.Equal(first.Data, patch[:artifactChunk]) || first.ChunkSHA != contract.SHA256(first.Data) {
		t.Fatalf("first chunk has %d bytes, next=%v, err=%v", len(first.Data), first.NextOffset, err)
	}
	req.Offset = *first.NextOffset
	last, err := r.ReadArtifact(t.Context(), req)
	if err != nil || string(last.Data) != "end" || last.NextOffset != nil || last.ChunkSHA != contract.SHA256([]byte("end")) {
		t.Fatalf("last chunk = %+v, %v", last, err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("!"), int64(len(patch)-1)); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(before, after) || before.Size() != after.Size() {
		t.Fatalf("fixture did not preserve inode and length: %v", err)
	}
	if chunk, err := r.ReadArtifact(t.Context(), req); err == nil || contract.PublicError(err).Code != ports.ErrInvalidEvidence || len(chunk.Data) != 0 {
		t.Fatalf("mutated artifact returned %d bytes, %v", len(chunk.Data), err)
	}
}
