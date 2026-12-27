package presentation

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestMemberHistoryProjectsPublicConflictReceipts(t *testing.T) {
	binding := ports.TaskBinding{ID: "task-00000000000000000000000000000001", Kind: ports.ChildTask}
	child := ports.ChildSnapshot{Task: binding, Document: ports.JSONDocument(`{
		"history": [
			{"generation":1,"conflict_repairs":{"internal-key":{
				"state":"resolved","program":"builtin","owner":"private-owner",
				"birth":"private-birth","pid":9876,"previous":{"state":"unknown"}
			}}},
			{"generation":2}
		]
	}`)}
	limit := 1
	view, err := MemberHistory(binding, child, ports.EvidenceRequest{Limit: &limit})
	if err != nil {
		t.Fatal(err)
	}
	var page struct {
		Items []struct {
			Generation ports.Generation
			Repairs    []ports.ConflictRepairEvidence `json:"conflict_repairs"`
		}
		Next *int `json:"next_cursor"`
	}
	if err := json.Unmarshal(view.Document, &page); err != nil {
		t.Fatal(err)
	}
	if page.Next == nil || *page.Next != 1 || len(page.Items) != 1 || page.Items[0].Generation != 1 ||
		len(page.Items[0].Repairs) != 1 || page.Items[0].Repairs[0].State != "resolved" {
		t.Fatalf("unexpected history %s", view.Document)
	}
	for _, private := range []string{"internal-key", "private-owner", "private-birth", "9876", "previous"} {
		if strings.Contains(string(view.Document), private) {
			t.Fatalf("history disclosed %q", private)
		}
	}
	cursor := int64(20)
	view, err = MemberHistory(binding, child, ports.EvidenceRequest{Cursor: &cursor})
	if err != nil || string(view.Document) != `{"items":[],"next_cursor":null}` {
		t.Fatalf("unexpected end of history %s, %v", view.Document, err)
	}
}
