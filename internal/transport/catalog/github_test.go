package catalog

import "testing"

import "github.com/Aias00/agent-task-orchestrator/internal/core/ports"

func TestGitHubOperationsCatalog(t *testing.T) {
	scopes := map[ports.Operation]ports.Scope{
		ports.OpGithubPREvidence: ports.ScopeRead,
		ports.OpGithubPRRefresh:  ports.ScopeControl,
		ports.OpGithubBoard:      ports.ScopeRead,
		ports.OpGithubSync:       ports.ScopeControl,
		ports.OpGithubRepoAdd:    ports.ScopeControl,
		ports.OpGithubRepoUpdate: ports.ScopeControl,
		ports.OpGithubRepoRemove: ports.ScopeControl,
	}
	local := ServerOperations(ports.LocalAuthority, false)
	cluster := ServerOperations(ports.ClusterAuthority, false)
	routes := RoutesFor(local)
	wantRoutes := map[ports.Operation]Route{
		ports.OpGithubPREvidence: {"GET", "/api/v1/github/pr-evidence", ports.OpGithubPREvidence},
		ports.OpGithubPRRefresh:  {"POST", "/api/v1/github/pr-evidence", ports.OpGithubPRRefresh},
		ports.OpGithubBoard:      {"GET", "/api/v1/github/board", ports.OpGithubBoard},
		ports.OpGithubSync:       {"POST", "/api/v1/github/sync", ports.OpGithubSync},
		ports.OpGithubRepoAdd:    {"POST", "/api/v1/github/repositories", ports.OpGithubRepoAdd},
		ports.OpGithubRepoUpdate: {"POST", "/api/v1/github/repositories/{repo}/update", ports.OpGithubRepoUpdate},
		ports.OpGithubRepoRemove: {"POST", "/api/v1/github/repositories/{repo}/remove", ports.OpGithubRepoRemove},
	}
	for op, scope := range scopes {
		meta, ok := Metadata(op)
		if !ok || meta.Scope != scope || meta.MCPTool != "ato_"+string(op) {
			t.Errorf("%s metadata = %+v, want scope %s with MCP tool", op, meta, scope)
		}
		if wantMutation := op != ports.OpGithubBoard && op != ports.OpGithubPREvidence; meta.Mutation != wantMutation {
			t.Errorf("%s mutation = %v, want %v", op, meta.Mutation, wantMutation)
		}
		if _, ok := local[op]; !ok {
			t.Errorf("%s missing from local server operations", op)
		}
		if _, ok := cluster[op]; ok {
			t.Errorf("%s must not be advertised on cluster authority", op)
		}
		route := wantRoutes[op]
		found := false
		for _, candidate := range routes {
			if candidate.Operation == op {
				found = true
				if candidate != route {
					t.Errorf("%s route = %+v, want %+v", op, candidate, route)
				}
			}
		}
		if !found {
			t.Errorf("%s has no local REST route", op)
		}
	}
}
