package presentation

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestProjectDispatchAssemblyReadLevelAndLegacyFields(t *testing.T) {
	view := ports.DispatchAssemblyView{EventID: 5, RunID: "run-fixture", Attempt: 1, PromptLimitBytes: ports.WorkerPromptLimitBytes,
		Assembly: &ports.ContextAssembly{Version: 1, Items: []ports.ContextItem{
			{Kind: "worker_contract", Required: true, Included: true, Bytes: new(169)},
			{Kind: "input_snapshot", Required: true, Included: true, Ref: &ports.EventRef{TaskID: "task-fixture", ID: 3}},
		}},
	}
	for _, role := range []ports.ProjectRole{ports.ProjectGuest, ports.ProjectMember} {
		projected := ProjectDispatchAssembly(view, role != ports.ProjectGuest)
		raw, err := json.Marshal(projected)
		if err != nil || !strings.Contains(string(raw), `"bytes":null`) || !strings.Contains(string(raw), `"bytes":169`) ||
			strings.Contains(string(raw), "raw_prompt_ref") || projected.RawPromptAvailable || projected.RawPromptNotice != "summary_and_assembly_only" {
			t.Fatalf("%s projection: %s (%v)", role, raw, err)
		}
		ref := projected.Items[1].Ref
		if role == ports.ProjectGuest && ref != nil || role == ports.ProjectMember && (ref == nil || ref.EventID != 3) {
			t.Fatalf("%s evidence reference: %+v", role, ref)
		}
	}
	view.Assembly = nil
	projected := ProjectDispatchAssembly(view, false)
	if projected.AssemblyStatus != "not_recorded" || projected.Items == nil || len(projected.Items) != 0 || projected.InputRevision != nil {
		t.Fatalf("legacy projection: %+v", projected)
	}
}
