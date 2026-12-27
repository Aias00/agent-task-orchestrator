package cli

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestReadArchiveEvidence(t *testing.T) {
	root := canonicalTempDir(t)
	dir := filepath.Join(root, "evidence")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "terminal.json")
	raw := []byte(`{"reference":"fixture receipt","run_id":"run-00000000000000000000000000000031","state":"canceled","task_id":"task-00000000000000000000000000000031"}`)
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	want := ports.ArchiveExecutionEnd{
		TaskID: "task-00000000000000000000000000000031", RunID: "run-00000000000000000000000000000031",
		Reference: "fixture receipt", State: "canceled", Digest: contract.SHA256(raw),
	}
	if got, err := readArchiveEvidence(path); err != nil || got == nil || *got != want {
		t.Fatalf("regular evidence = %+v, want %+v: %v", got, want, err)
	}
	leafLink := filepath.Join(dir, "link.json")
	if err := os.Symlink(path, leafLink); err != nil {
		t.Fatal(err)
	}
	parentLink := filepath.Join(root, "alias")
	if err := os.Symlink(dir, parentLink); err != nil {
		t.Fatal(err)
	}
	for name, linked := range map[string]string{
		"leaf":   leafLink,
		"parent": filepath.Join(parentLink, filepath.Base(path)),
	} {
		t.Run(name, func(t *testing.T) {
			var api *ports.APIError
			if got, err := readArchiveEvidence(linked); got != nil || !errors.As(err, &api) || api.Code != ports.ErrInvalidEvidence {
				t.Fatalf("symlink evidence = %+v, want %s: %v", got, ports.ErrInvalidEvidence, err)
			}
		})
	}
}
