package contract

import (
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestRepositoryProvisionRemoteAndSchema(t *testing.T) {
	for _, raw := range []string{
		"https://token@example.invalid/a.git", "https://example.invalid/a?credential=value",
		"https://example.invalid/a#", "https://example.invalid/a/%2e%2e/b", "https://example.invalid/a/../b",
		"user@example.invalid:../repo", "-oProxyCommand@example.invalid:repo", "file:///tmp/repo", "/tmp/repo", "ext::anything", "http://example.invalid/a", "ssh://git:token@example.invalid/a",
		"https://localhost./repo", "git@localhost:repo", "https://127.0.0.2/repo", "ssh://git@[::1]/repo",
		"https://169.254.169.254/repo", "ssh://git@[fe80::1]/repo", "0.0.0.0:repo", "https://[::]/repo",
		"https://10.0.0.1/repo", "git@172.16.0.1:repo", "ssh://192.168.0.1/repo",
		"https://127.0.0.1./repo", "git@127.0.0.1.:repo",
		"https://169.254.169.254./repo", "git@169.254.169.254.:repo",
		"https://10.0.0.1./repo", "git@10.0.0.1.:repo",
		"https://0.0.0.0./repo", "git@0.0.0.0.:repo",
		"https://2130706433/repo", "git@2130706433:repo",
		"https://0x7f000001/repo", "git@0x7f000001:repo",
		"https://127.1/repo", "git@127.1:repo",
		"https://017700000001/repo", "git@017700000001:repo",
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
		"https://203.0.113.4/team/repo.git":              "https://203.0.113.4/team/repo.git",
	} {
		got, err := ManagedRemote(raw)
		if err != nil || got != want {
			t.Errorf("managed remote %q = %q, %v", raw, got, err)
		}
	}
	if ManagedRepoAlias("operator-a", remote) == ManagedRepoAlias("operator-b", remote) {
		t.Fatal("managed alias is shared by distinct principals")
	}
	args := map[string]any{"node": "edge", "remote": "https://example.invalid/team/p.git", "request_id": "once"}
	if err := CheckArguments(ports.OpRepositoryProvision, args, ArgumentSurface{Cluster: true}); err != nil {
		t.Fatal(err)
	}
	if err := CheckArguments(ports.OpRepositoryProvision, args, ArgumentSurface{}); err == nil {
		t.Fatal("managed repository operation exposed locally")
	}
}
