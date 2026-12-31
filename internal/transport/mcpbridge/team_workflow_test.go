package mcpbridge

import (
	"path/filepath"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/ingress"
)

func TestTeamWorkflowMCPApprovalFields(t *testing.T) {
	fields := operationSchema(catalog.TeamWorkflowAction).Properties
	for name, kind := range map[string]string{"request_id": "string", "expected_revision": "integer", "repair": "object", "impact_sha256": "string"} {
		if fields[name] == nil || fields[name].Type != kind {
			t.Fatalf("workflow tool field %q should accept %s", name, kind)
		}
	}
}

func TestTeamWorkflowMCPUsesAuthenticatedProjectStore(t *testing.T) {
	ctx, root := t.Context(), t.TempDir()
	t.Setenv("ATO_HOME", filepath.Join(root, "ato"))
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex"))
	db := filepath.Join(root, "tasks.db")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(sqlite.MigrateProjects(ctx, db, "fixture-mcp"))
	store, err := sqlite.OpenProjects(ctx, db, "fixture-mcp", false)
	must(err)
	defer store.Close()
	a := &application.Projects{Repository: store}
	id := ports.PrincipalID("fixture-human")
	p := auth.Principal{Name: id, Authority: ports.LocalAuthority, Scopes: map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeControl: true}}
	caller := auth.NetworkCaller(p, ports.OriginMCP, ports.LocalAuthority)
	admin := application.ProjectIdentityAdmin{Repository: store}
	must(admin.PutPrincipal(ctx, ports.ProjectPrincipal{ID: id, Kind: ports.HumanPrincipal, Active: true}))
	workspace, err := a.CreateWorkspace(ctx, caller, "team-w", "Fixture workspace")
	must(err)
	project, err := a.CreateProject(ctx, caller, "team-p", workspace.ID, "Fixture project", []ports.RepoAlias{"demo"})
	must(err)
	gw := &gateway.Gateway{Backend: gateway.Backend{ProjectCommands: a, ProjectQueries: a, Workbench: a, Resources: a, Automation: a, Identity: a}}
	server, err := newServerForTransport(gw, p, ingress.MCPStdio, false)
	must(err)
	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "fixture", Version: "1"}, nil)
	x, y := mcpsdk.NewInMemoryTransports()
	session, err := server.Connect(ctx, x, nil)
	must(err)
	defer session.Close()
	remote, err := client.Connect(ctx, y, nil)
	must(err)
	defer remote.Close()
	input := map[string]any{"project_id": project.ID, "kind": "skill", "name": "procedures", "expected_revision": 0, "request_id": "mcp-write",
		"body": map[string]any{"source": "fixture", "source_revision": "v1", "text": "Use the authorization in the task contract."}}
	reply, err := remote.CallTool(ctx, &mcpsdk.CallToolParams{Name: "ato_team_resource_save", Arguments: input})
	must(err)
	if reply.IsError || len(reply.Content) == 0 {
		t.Fatalf("MCP did not persist skill: %+v", reply)
	}
	list, err := a.TeamResources(ctx, caller, project.ID, ports.TeamSkill, nil)
	must(err)
	if len(list) != 1 || list[0].Revision != 1 || list[0].Actor != id {
		t.Fatalf("wrong recorded MCP actor/revision: %+v", list)
	}
	must(admin.PutPrincipal(ctx, ports.ProjectPrincipal{ID: id, Kind: ports.HumanPrincipal, Active: false}))
	reply, err = remote.CallTool(ctx, &mcpsdk.CallToolParams{Name: "ato_team_resource_save", Arguments: input})
	must(err)
	payload, owned := reply.StructuredContent.(map[string]any)
	code, _ := payload["error"].(map[string]any)
	if !reply.IsError || !owned || payload["data"] != nil || code["code"] != "FORBIDDEN" {
		t.Fatalf("revoked MCP session replayed a private receipt: %+v", reply)
	}
}
