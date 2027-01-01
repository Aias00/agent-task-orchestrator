package cluster

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
)

func repoGit(t *testing.T, root string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "/usr/bin/git", append([]string{"-C", root, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid"}, args...)...)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "GIT_ALLOW_PROTOCOL=file", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %s (%v)", args, out, err)
	}
	return strings.TrimSpace(string(out))
}

func repositoryFixture(t *testing.T) (ports.Repository, ports.GitOID, ports.GitOID) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repoGit(t, root, "init", "--bare", "-b", "main", "origin.git")
	repoGit(t, root, "clone", "./origin.git", "writer")
	writer := filepath.Join(root, "writer")
	repoGit(t, writer, "commit", "--allow-empty", "-m", "first")
	repoGit(t, writer, "push", "origin", "HEAD:refs/heads/main")
	repoGit(t, root, "clone", "-o", "upstream", "./origin.git", "node")
	node := filepath.Join(root, "node")
	old := repoGit(t, node, "rev-parse", "HEAD")
	repoGit(t, writer, "commit", "--allow-empty", "-m", "requested")
	oid := repoGit(t, writer, "rev-parse", "HEAD")
	repoGit(t, writer, "tag", "remote-only")
	repoGit(t, writer, "commit", "--allow-empty", "-m", "tip")
	repoGit(t, writer, "push", "--tags", "origin", "HEAD:refs/heads/main")
	repoGit(t, node, "config", "remote.upstream.fetch", "+refs/heads/*:refs/heads/*")
	return ports.Repository{Alias: "demo", Root: node, Key: ports.RepoKey(filepath.Join(node, ".git"))}, ports.GitOID(old), ports.GitOID(oid)
}

func repositoryValidationSource(t *testing.T, alias ports.RepoAlias, node ports.NodeID, base ports.GitOID, parent bool) ports.SpecSource {
	t.Helper()
	worker := map[string]any{
		"objective": "fixture", "scope": "fixture", "authorization": "fixture",
		"acceptance": []map[string]any{{"id": "inspect", "kind": "manual", "description": "Inspect fixture"}},
	}
	spec := map[string]any{"schema_version": 1, "repo": alias, "base_ref": base, "worker_contract": worker}
	if parent {
		spec["integration_node_id"], spec["final_node_id"], spec["max_parallel"] = node, node, 1
		spec["children"] = []map[string]any{{
			"child_key": "child", "execution_node_id": node, "depends_on": []string{}, "worker_contract": worker,
		}}
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	return ports.SpecSource{RawSpec: raw, RepoAlias: alias, Node: &node}
}

func TestValidateFetchesWhitelistedBase(t *testing.T) {
	repo, old, oid := repositoryFixture(t)
	b := ports.NodeBinding{Cluster: "fixture", Node: "worker", Instance: "bound"}
	runtime := ports.RuntimeInstance{Binding: &b, Declaration: ports.RuntimeDeclaration{Policy: ports.ObserverOnly}}
	node := &Node{Binding: b, Codec: contract.Codec{Exec: platform.Executor{}, ATOHome: t.TempDir()},
		Observation: func(context.Context) (ports.NodeObservation, error) {
			return ports.NodeObservation{Binding: b, Ready: true, Runtime: &runtime}, nil
		},
		Repositories: map[ports.RepoAlias]ports.Repository{repo.Alias: repo}}
	q := repositoryValidationSource(t, repo.Alias, b.Node, oid, false)
	for _, policy := range []AutoFetchPolicy{
		{},
		{Repositories: []ports.RepoAlias{repo.Alias}, Remote: "upstream"},
		{Enabled: true, Remote: "upstream"},
		{Enabled: true, Repositories: []ports.RepoAlias{repo.Alias}, Remote: "missing"},
	} {
		node.AutoFetch = policy
		if _, err := node.Validate(t.Context(), b, q); errorCode(err) != ports.ErrBaseCommitUnavailable {
			t.Fatalf("policy %+v: %v", policy, err)
		}
	}
	node.AutoFetch = AutoFetchPolicy{Enabled: true, Repositories: []ports.RepoAlias{repo.Alias}, Remote: "upstream"}
	for _, invalid := range []ports.SpecSource{
		{RawSpec: q.RawSpec, RepoAlias: "unknown"}, {RawSpec: q.RawSpec, RepoAlias: repo.Alias, LocalRepoPath: repo.Root},
		{RawSpec: q.RawSpec, RepoAlias: repo.Alias, SpecDirectory: repo.Root},
	} {
		if _, err := node.Validate(t.Context(), b, invalid); errorCode(err) != ports.ErrInvalidRepo {
			t.Fatal(err)
		}
	}
	if commitAt(t.Context(), repo, string(oid)) != "" {
		t.Fatal("base fetched before authorization")
	}
	parent := repositoryValidationSource(t, repo.Alias, b.Node, oid, true)
	if _, err := node.ValidateParent(t.Context(), b, parent); err != nil {
		t.Fatal(err)
	}
	fetched := node.LastBaseFetch(repo.Alias)
	if fetched == nil || fetched.Result != "fetched" || !fetched.ValidAt(time.Now()) {
		t.Fatalf("fetch evidence %+v", fetched)
	}
	state := node.AutoFetch.ObserveRepository(t.Context(), repo)
	if state.HeadCommit != old || state.RemoteHeadCommit != old || !state.AutoFetchEnabled || state.Error != "" || state.ObservedAt.IsZero() {
		t.Fatalf("state %+v", state)
	}
	if v, err := node.Validate(t.Context(), b, q); err != nil || v.Spec.Base != oid {
		t.Fatalf("base %s, err %v", v.Spec.Base, err)
	}
	absent := repositoryValidationSource(t, repo.Alias, b.Node, ports.GitOID(strings.Repeat("0", len(oid))), false)
	if _, err := node.Validate(t.Context(), b, absent); errorCode(err) != ports.ErrBaseCommitUnavailable {
		t.Fatalf("unavailable remote base: %v", err)
	}
	failed := node.LastBaseFetch(repo.Alias)
	if failed == nil || (failed.Result != "base_unavailable" && failed.Result != "fetch_failed") || failed.LastSuccess == nil || !failed.LastSuccess.Equal(fetched.At) || !failed.ValidAt(time.Now()) || node.LastBaseFetch("unknown") != nil {
		t.Fatalf("failed fetch evidence %+v", failed)
	}
}

func TestConcurrentStandaloneAutoFetch(t *testing.T) {
	repo, old, oid := repositoryFixture(t)
	b := ports.NodeBinding{Node: "worker", Instance: "bound"}
	node := &Node{Binding: b, Codec: contract.Codec{Exec: platform.Executor{}, ATOHome: t.TempDir()},
		Repositories: map[ports.RepoAlias]ports.Repository{repo.Alias: repo}, AutoFetch: AutoFetchPolicy{Enabled: true, Remote: "upstream", Repositories: []ports.RepoAlias{repo.Alias}}}
	source := repositoryValidationSource(t, repo.Alias, b.Node, oid, false)
	dirty := filepath.Join(repo.Root, "dirty")
	if err := os.WriteFile(dirty, []byte("staged"), 0600); err != nil {
		t.Fatal(err)
	}
	repoGit(t, repo.Root, "add", "dirty")
	if err := os.WriteFile(dirty, []byte("unstaged"), 0600); err != nil {
		t.Fatal(err)
	}
	beforeRefs := repoGit(t, repo.Root, "show-ref")
	start := make(chan struct{})
	results := make(chan error, 4)
	for range cap(results) {
		go func() {
			<-start
			_, err := node.Validate(t.Context(), b, source)
			results <- err
		}()
	}
	close(start)
	for range cap(results) {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if repoGit(t, repo.Root, "show-ref") != beforeRefs || commitAt(t.Context(), repo, "HEAD") != old || repoGit(t, repo.Root, "show", ":dirty") != "staged" {
		t.Fatal("auto-fetch changed a ref or the index")
	}
	if data, err := os.ReadFile(dirty); err != nil || string(data) != "unstaged" {
		t.Fatal("working tree changed")
	}
	// A waiter observes its own deadline while a different fetch holds the slot.
	slot, _ := node.fetchLocks.Load(repo.Key)
	slot.(chan struct{}) <- struct{}{}
	defer func() { <-slot.(chan struct{}) }()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if got, missing, _ := node.fetchNodeBase(ctx, repo, string(oid)); got != "" || missing || ctx.Err() != context.DeadlineExceeded {
		t.Fatal("waiter ignored its deadline")
	}
}

type rejectOIDFetch struct {
	platform.Executor
	t     *testing.T
	oid   ports.GitOID
	calls int
}

func (e *rejectOIDFetch) Run(ctx context.Context, q ports.ExecRequest, h ports.ExecHooks) (ports.ProcessResult, error) {
	e.calls++
	if !slices.Contains(q.Env, "GIT_TERMINAL_PROMPT=0") {
		e.t.Fatal("interactive git")
	}
	if slices.Contains(q.Argv, "fetch") && !slices.Contains(q.Argv, "--no-tags") {
		e.t.Fatal("fetch includes tags")
	}
	if slices.Contains(q.Argv, string(e.oid)) {
		return ports.ProcessResult{ExitCode: new(1)}, nil
	}
	return e.Executor.Run(ctx, q, h)
}

func TestAutoFetchAdvertisedBranchesFallback(t *testing.T) {
	repo, old, oid := repositoryFixture(t)
	reject := &rejectOIDFetch{t: t, oid: oid}
	before := repoGit(t, repo.Root, "show-ref")
	if got, missing := gitops.FetchNodeBase(t.Context(), repo, "upstream", string(oid), reject); got != oid || missing || reject.calls != 3 || commitAt(t.Context(), repo, string(oid)) != oid {
		t.Fatal("fallback failed")
	}
	if repoGit(t, repo.Root, "show-ref") != before || commitAt(t.Context(), repo, "HEAD") != old {
		t.Fatal("fallback changed refs")
	}
	repoGit(t, repo.Root, "symbolic-ref", "--delete", "refs/remotes/upstream/HEAD")
	state := (AutoFetchPolicy{Remote: "upstream"}).ObserveRepository(t.Context(), repo)
	if state.HeadCommit != old || state.RemoteHeadCommit != "" || state.Error != ports.ErrBaseCommitUnavailable || state.AutoFetchEnabled {
		t.Fatalf("partial state: %+v", state)
	}
}

func TestRepositoryStatesFollowAliasGrants(t *testing.T) {
	node := ports.NodeObservation{Binding: ports.NodeBinding{Node: "worker"}, Repositories: []ports.RepoAlias{"public", "restricted"},
		RepositoryStates: []ports.RepositoryState{{Alias: "restricted"}, {Alias: "public"}}}
	a := clusterReviewAuthority{node: node}
	s := Service{Authority: a, Auth: Grants{Authority: a, Principals: map[ports.PrincipalID]PrincipalGrant{"reader": {
		Scopes: map[ports.Scope]bool{ports.ScopeRead: true}, Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{"worker": {"public": true}},
	}}}}
	for _, origin := range []ports.Origin{ports.OriginCLI, ports.OriginMCP, ports.OriginREST} {
		nodes, err := s.Nodes(t.Context(), ports.Caller{Authority: ports.ClusterAuthority, Principal: "reader", Origin: origin})
		if err != nil || len(nodes) != 1 || len(nodes[0].RepositoryStates) != 1 || nodes[0].RepositoryStates[0].Alias != "public" {
			t.Fatalf("visible states %+v, %v", nodes, err)
		}
	}
}

func TestAutoFetchPolicyDefaults(t *testing.T) {
	var policy AutoFetchPolicy
	if !policy.enabled("demo") || policy.remote() != "origin" || policy.timeout() != 30*time.Second {
		t.Fatal("unexpected defaults")
	}
	for _, config := range []string{`{"enabled":false}`, `{"enabled":true,"repositories":[]}`} {
		if err := json.Unmarshal([]byte(config), &policy); err != nil || policy.enabled("demo") {
			t.Fatalf("explicit policy %s enabled fetching: %v", config, err)
		}
	}
}

func TestAutoFetchNodeBaseRef(t *testing.T) {
	repo, old, ancestor := repositoryFixture(t)
	writer := filepath.Join(filepath.Dir(repo.Root), "writer")
	tip := ports.GitOID(repoGit(t, writer, "rev-parse", "HEAD"))
	repoGit(t, repo.Root, "remote", "rename", "upstream", "origin")
	b := ports.NodeBinding{Node: "worker", Instance: "fixture"}
	n := Node{Binding: b, Codec: contract.Codec{Exec: platform.Executor{}, ATOHome: t.TempDir()},
		Repositories: map[ports.RepoAlias]ports.Repository{repo.Alias: repo}}
	refs := repoGit(t, repo.Root, "show-ref")
	check := func(ref, want ports.GitOID) {
		t.Helper()
		source := repositoryValidationSource(t, repo.Alias, b.Node, ref, false)
		v, err := n.Validate(t.Context(), b, source)
		if err != nil || v.Spec.Base != want || !strings.Contains(string(v.Spec.Document), `"base_ref":"`+string(want)+`"`) ||
			!strings.Contains(string(v.Preview), `"base_commit":"`+string(want)+`"`) {
			t.Fatalf("ref %s: base %s, error %v", ref, v.Spec.Base, err)
		}
	}
	check(ancestor, ancestor)
	check("main", tip)
	check("origin/main", tip)
	if repoGit(t, repo.Root, "show-ref") != refs {
		t.Fatal("validation changed local refs")
	}
	repoGit(t, repo.Root, "remote", "remove", "origin")
	check("main", old)
	missing := repositoryValidationSource(t, repo.Alias, b.Node, "missing", false)
	if _, err := n.Validate(t.Context(), b, missing); errorCode(err) != ports.ErrBaseCommitUnavailable {
		t.Fatalf("missing offline branch: %v", err)
	}
}

func TestReviewDeletedRemoteBranch(t *testing.T) {
	repo, old, advertised := repositoryFixture(t)
	writer := filepath.Join(filepath.Dir(repo.Root), "writer")
	repoGit(t, repo.Root, "remote", "rename", "upstream", "origin")
	repoGit(t, writer, "push", "origin", string(old)+":refs/heads/retired")
	repoGit(t, repo.Root, "fetch", "origin", "refs/heads/retired:refs/remotes/origin/retired")
	repoGit(t, writer, "push", "origin", string(advertised)+":refs/heads/retired")
	b := ports.NodeBinding{Node: "worker", Instance: "fixture"}
	n := Node{Binding: b, Codec: contract.Codec{Exec: platform.Executor{}, ATOHome: t.TempDir()}, Repositories: map[ports.RepoAlias]ports.Repository{repo.Alias: repo}}
	refs := []ports.GitOID{"origin/retired", "remotes/origin/retired", "refs/remotes/origin/retired"}
	check := func(phase string, want ports.GitOID, code ports.ErrorCode) {
		t.Helper()
		for _, ref := range refs {
			source := repositoryValidationSource(t, repo.Alias, b.Node, ref, false)
			v, err := n.Validate(t.Context(), b, source)
			if (code == "" && err != nil) || (code != "" && errorCode(err) != code) || v.Spec.Base != want {
				t.Fatalf("%s: %s resolved to %s, want %s, error=%v", phase, ref, v.Spec.Base, want, err)
			}
		}
	}
	check("advertised branch", advertised, "")
	repoGit(t, writer, "push", "origin", "--delete", "retired")
	if got := repoGit(t, repo.Root, "ls-remote", "origin", "refs/heads/retired"); got != "" {
		t.Fatal("branch still exists")
	}
	check("deleted branch", "", ports.ErrBaseCommitUnavailable)
	repoGit(t, repo.Root, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "offline.git"))
	check("offline fallback", old, "")
}
