package webhook

import (
	"encoding/json"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestChannelRouteSubmitsOrdinaryTaskWithoutGit(t *testing.T) {
	spec := json.RawMessage(`{"schema_version":1,"worker_contract":{"objective":"Write a report","scope":"Ordinary report","authorization":"Read material and write files","acceptance":[{"id":"report","kind":"manual","description":"Review report"}]}}`)
	for _, fixture := range []struct {
		provider  string
		sender    string
		validator func(string) bool
	}{
		{"feishu", "ou_fixture", feishuSender},
		{"telegram", "123", func(id string) bool { return id == "123" }},
	} {
		t.Run(fixture.provider, func(t *testing.T) {
			r, err := compileChannelRoute(routeConfig{Spec: spec, SenderOpenIDs: []string{fixture.sender}}, fixture.validator, false)
			if err != nil {
				t.Fatal(err)
			}
			m := message{provider: fixture.provider, app: "fixture", tenant: "fixture", chat: "fixture", sender: fixture.sender, id: "fixture", material: "The new material"}
			got, err := r.freeze(m)
			if err != nil {
				t.Fatal(err)
			}
			var request map[string]json.RawMessage
			if err := json.Unmarshal(got.request, &request); err != nil || len(request) != 1 {
				t.Fatalf("unexpected network request: %s (%v)", got.request, err)
			}
			frozen, _, err := contract.NormalizeWorkspace(ports.SpecSource{RawSpec: request["spec"]}, ports.Repository{})
			if err != nil || frozen.Contract.Objective == "Write a report" {
				t.Fatalf("ordinary spec did not retain material: %+v (%v)", frozen.Contract, err)
			}
		})
	}
}
