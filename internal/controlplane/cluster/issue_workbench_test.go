package cluster

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type issueGrantAuthority struct {
	ServiceAuthority
	parent ports.ParentSnapshot
}

func (a issueGrantAuthority) ResolveMember(context.Context, ports.TaskID) (*ports.TaskBinding, error) {
	return nil, nil
}

func (a issueGrantAuthority) Parent(context.Context, ports.TaskID) (ports.ParentSnapshot, error) {
	return a.parent, nil
}

func TestIssueWorkbenchClusterSharedEvidenceFences(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("ATO_HOME", filepath.Join(tmp, "ato"))
	t.Setenv("CODEX_HOME", filepath.Join(tmp, "codex"))
	task := ports.TaskID("task-" + strings.Repeat("1", 32))
	c := ports.Caller{Principal: "guest", Origin: ports.OriginREST, Authority: ports.ClusterAuthority}
	authority := issueGrantAuthority{parent: ports.ParentSnapshot{
		Task:       ports.TaskBinding{ID: task, Owner: "owner", Kind: ports.ParentTask},
		Definition: ports.ParentDefinition{NodeRepositories: map[ports.NodeID]ports.Repository{"n": {Alias: "repo"}}},
	}}
	grant := PrincipalGrant{Scopes: map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeControl: true},
		Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{"n": {"repo": true}}}
	auth := Grants{Authority: authority, Principals: map[ports.PrincipalID]PrincipalGrant{"guest": grant}}
	r := ports.AuthorityRequest{Caller: c, Operation: ports.OpStatus, Task: &ports.TaskTarget{TaskID: task}}
	check := func(ctx context.Context, expected ports.ErrorCode) {
		t.Helper()
		_, err := auth.Authorize(ctx, r)
		if expected == "" && err == nil {
			return
		}
		var api *ports.APIError
		if !errors.As(err, &api) || api.Code != expected {
			t.Fatalf("error %v, expected %v", err, expected)
		}
	}
	check(t.Context(), ports.ErrNotFound)
	link := ports.IssueTaskLink{Root: task, Owner: "owner", Primary: true, Shared: true, Control: ports.TaskControl{Authority: ports.ClusterAuthority, ID: "fixture"}}
	ctx := ports.WithProjectEvidence(t.Context(), c, link)
	check(ctx, "")
	r.Operation = ports.OpInputAdd
	check(ctx, ports.ErrNotFound)
	r.Operation = ports.OpStatus
	link.Owner = "previous-owner"
	check(ports.WithProjectEvidence(t.Context(), c, link), ports.ErrNotFound)
	grant.Repositories["n"]["repo"] = false
	check(ctx, ports.ErrNotFound)
}
