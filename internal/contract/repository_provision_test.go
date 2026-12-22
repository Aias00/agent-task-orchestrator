package contract

import (
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestRepositoryProvisionRemoteAndSchema(t *testing.T) {
	for _, raw := range []string{
		"https://token@example.invalid/a.git", "https://example.invalid/a?credential=value",
		"https://example.invalid/a#", "https://example.invalid/a/%2e%2e/b", "https://example.invalid/a/../b",
		"user@example.invalid:../repo", "-oProxyCommand@example.invalid:repo", "file:///tmp/repo", "/tmp/repo", "ext::anything", "http://example.invalid/a", "ssh://git:token@example.invalid/a",
	} {
		if _, err := ManagedRemote(raw); err == nil {
			t.Errorf("accepted unsafe repository form %q", raw)
		}
	}
	remote, err := ManagedRemote("https://Example.Invalid:443/team/p.git")
	if err != nil || remote != "https://example.invalid/team/p.git" {
		t.Fatalf("canonical remote %q (%v)", remote, err)
	}
	for raw, want := range map[string]string{
		"ssh://builder@Example.Invalid:22/team/repo.git": "ssh://builder@example.invalid/team/repo.git",
		"builder@Example.Invalid:team/repo.git":          "builder@example.invalid:team/repo.git",
		"Example.Invalid:/srv/repo.git":                  "example.invalid:/srv/repo.git",
	} {
		got, err := ManagedRemote(raw)
		if err != nil || got != want {
			t.Errorf("managed remote %q = %q, %v", raw, got, err)
		}
	}
	if ManagedRepoAlias("operator-a", remote) == ManagedRepoAlias("operator-b", remote) {
		t.Fatal("managed alias is shared by distinct principals")
	}
	raw := ports.JSONDocument(`{"node":"edge","remote":"https://example.invalid/team/p.git","request_id":"once"}`)
	if _, err := ValidateArguments(ports.OpRepositoryProvision, raw, true); err != nil {
		t.Fatal(err)
	}
	if _, err := ValidateArguments(ports.OpRepositoryProvision, raw, false); err == nil {
		t.Fatal("managed repository operation exposed locally")
	}
}
