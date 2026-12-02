package sqlite

import (
	"context"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

type archiveGroupObservation struct {
	r2Inspector
	disposition ports.ProcessDisposition
	group       int
}

func (p *archiveGroupObservation) Inspect(_ context.Context, id ports.ProcessIdentity) (ports.ProcessObservation, error) {
	return ports.ProcessObservation{Identity: id, Disposition: p.disposition, GroupID: &p.group}, nil
}

func TestArchiveRecycledProcessGroup(t *testing.T) {
	original := ports.ProcessIdentity{PID: 42, Birth: strings.Repeat("a", 64)}
	current := ports.ProcessIdentity{PID: 42, Birth: strings.Repeat("b", 64)}
	p := archiveGroupObservation{r2Inspector: r2Inspector{members: []ports.ProcessIdentity{current}}, disposition: ports.ProcessOther, group: 42}
	if err := archiveProcessExited(t.Context(), &p, original); err != nil {
		t.Fatalf("recycled group blocked archive: %v", err)
	}
	p.group = 12
	if err := archiveProcessExited(t.Context(), &p, original); err == nil {
		t.Fatal("accepted a group with unresolved membership")
	}
	p.group = 42
	p.disposition = ports.ProcessLive
	if err := archiveProcessExited(t.Context(), &p, original); err == nil {
		t.Fatal("accepted an active task process")
	}
}
