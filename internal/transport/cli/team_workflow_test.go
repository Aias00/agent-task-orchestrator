package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
)

func TestTeamWorkflowCLIPersistsAndReplaysResource(t *testing.T) {
	ctx, root := t.Context(), t.TempDir()
	t.Setenv("ATO_HOME", filepath.Join(root, "ato"))
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex"))
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	db := filepath.Join(root, "tasks.db")
	must(sqlite.MigrateProjects(ctx, db, "fixture-cli"))
	store, err := sqlite.OpenProjects(ctx, db, "fixture-cli", false)
	must(err)
	defer store.Close()
	a := &application.Projects{Repository: store}
	p, err := a.DefaultLocalProject(ctx, auth.LocalCaller(), []ports.RepoAlias{"demo"})
	must(err)
	args, err := json.Marshal(map[string]any{"project_id": p.ID, "kind": "skill", "name": "fixture", "request_id": "cli-fixed",
		"body": map[string]any{"source": "fixture", "source_revision": "v1", "text": "Use the authorized checks."}})
	must(err)
	path := filepath.Join(root, "args.json")
	must(os.WriteFile(path, args, 0600))
	var out, stderr bytes.Buffer
	opts := Options{Gateway: &gateway.Gateway{Backend: gateway.Backend{ProjectCommands: a, ProjectQueries: a, Workbench: a, Resources: a, Automation: a, Identity: a}}, Out: &out, Err: &stderr}
	for attempt := 0; attempt < 2; attempt++ {
		out.Reset()
		if exit := Run(ctx, opts, []string{"project", "collaborate", "team_resource_save", "--json", path}); exit != 0 {
			t.Fatalf("CLI exit %d: %s %s", exit, out.String(), stderr.String())
		}
		var reply envelope.Result
		must(json.Unmarshal(out.Bytes(), &reply))
		var receipt ports.TeamResource
		must(json.Unmarshal(reply.Data, &receipt))
		if !reply.OK || receipt.Revision != 1 || receipt.Actor != "@local" {
			t.Fatalf("CLI returned a different revision: %+v", reply)
		}
	}
	items, err := a.TeamResources(ctx, auth.LocalCaller(), p.ID, ports.TeamSkill, nil)
	must(err)
	if len(items) != 1 || items[0].Revision != 1 {
		t.Fatalf("idempotent replay rewrote the resource: %+v", items)
	}
}
