package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

type AutoFetchPolicy struct {
	Enabled        bool              `json:"enabled"`
	Repositories   []ports.RepoAlias `json:"repositories,omitempty"`
	Remote         string            `json:"remote,omitempty"`
	TimeoutSeconds *int              `json:"timeout_seconds,omitempty"`
}

func (p AutoFetchPolicy) remote() string {
	if p.Remote == "" {
		return "origin"
	}
	return p.Remote
}

func (p AutoFetchPolicy) timeout() time.Duration {
	if p.TimeoutSeconds == nil {
		return 30 * time.Second
	}
	return time.Duration(*p.TimeoutSeconds) * time.Second
}

var remoteName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)

func (p AutoFetchPolicy) Validate(repos map[ports.RepoAlias]ports.Repository) error {
	name := p.remote()
	bad := contract.Error(ports.ErrInvalidServerConfig, nil)
	if !remoteName.MatchString(name) || strings.Contains(name, "..") || strings.HasSuffix(name, ".") ||
		strings.HasSuffix(name, ".lock") || p.TimeoutSeconds != nil && (*p.TimeoutSeconds < 5 || *p.TimeoutSeconds > 120) {
		return bad
	}
	seen := map[ports.RepoAlias]bool{}
	for _, alias := range p.Repositories {
		if _, ok := repos[alias]; !ok || !contract.ValidAlias(string(alias)) || seen[alias] {
			return bad
		}
		seen[alias] = true
	}
	return nil
}

func (p AutoFetchPolicy) enabled(alias ports.RepoAlias) bool {
	return p.Enabled && slices.Contains(p.Repositories, alias)
}

func commitAt(ctx context.Context, repo ports.Repository, ref string) ports.GitOID {
	value, err := bundleGitText(ctx, repo.Root, "--git-dir="+string(repo.Key), "rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
	oid := ports.GitOID(value)
	if err != nil || !contract.ValidOID(oid) {
		return ""
	}
	return oid
}

// ObserveRepository reads only local refs. A missing remote-tracking HEAD is
// common in manually initialized repositories and leaves local HEAD visible.
func (p AutoFetchPolicy) ObserveRepository(ctx context.Context, repo ports.Repository) ports.RepositoryState {
	s := ports.RepositoryState{Alias: repo.Alias, AutoFetchEnabled: p.enabled(repo.Alias), ObservedAt: time.Now().UTC()}
	if err := verifyRepository(ctx, repo); err != nil {
		s.Error = ports.ErrInvalidRepo
		return s
	}
	s.HeadCommit = commitAt(ctx, repo, "HEAD")
	s.RemoteHeadCommit = commitAt(ctx, repo, "refs/remotes/"+p.remote()+"/HEAD")
	if s.HeadCommit == "" || s.RemoteHeadCommit == "" {
		s.Error = ports.ErrBaseCommitUnavailable
	}
	return s
}

func normalizeWithFetch[T any](ctx context.Context, n *Node, request ports.SpecNormalization, normalize func(context.Context, ports.SpecNormalization) (T, error)) (T, error) {
	result, err := normalize(ctx, request)
	if errorCode(err) != ports.ErrBaseCommitUnavailable || !n.AutoFetch.enabled(request.Source.RepoAlias) {
		return result, err
	}
	var raw struct {
		Base ports.GitOID `json:"base_ref"`
	}
	if json.Unmarshal(request.Source.RawSpec, &raw) != nil || !contract.ValidOID(raw.Base) {
		return result, err
	}
	if !n.ensureBase(ctx, request.Repository, raw.Base) {
		return result, err
	}
	return normalize(ctx, request)
}

func (n *Node) ensureBase(ctx context.Context, repo ports.Repository, oid ports.GitOID) bool {
	ctx, cancel := context.WithTimeout(ctx, n.AutoFetch.timeout())
	defer cancel()
	lock, _ := n.fetchLocks.LoadOrStore(repo.Key, make(chan struct{}, 1))
	slot := lock.(chan struct{})
	select {
	case slot <- struct{}{}:
		defer func() { <-slot }()
	case <-ctx.Done():
		return false
	}
	if verifyRepository(ctx, repo) != nil {
		return false
	}
	// Another validator may already have fetched this commit.
	if commitAt(ctx, repo, string(oid)) == oid {
		return true
	}
	remote := n.AutoFetch.remote()
	// An unknown remote argument to fetch can be interpreted as a local path.
	if url, err := bundleGitText(ctx, repo.Root, "--git-dir="+string(repo.Key), "config", "--get", "remote."+remote+".url"); err != nil || url == "" {
		return false
	}
	return fetchBase(ctx, repo, remote, oid, platform.Executor{})
}

func fetchBase(ctx context.Context, repo ports.Repository, remote string, oid ports.GitOID, executor ports.Exec) bool {
	run := func(stdin []byte, args ...string) ([]byte, bool) {
		options := []string{"/usr/bin/git", "-C", repo.Root, "--git-dir=" + string(repo.Key), "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false",
			"-c", "remote." + remote + ".followRemoteHEAD=never", "-c", "credential.interactive=false"}
		out, err := executor.Run(ctx, ports.ExecRequest{Role: ports.ProcessProbe, Argv: append(options, args...),
			Directory: "/", Stdin: stdin, NewSession: true, MaxOutputBytes: 1 << 20,
			Env: []string{"PATH=/usr/bin:/bin", "LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
				"GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=/usr/bin/false", "GIT_SSH_COMMAND=ssh -o BatchMode=yes", "GIT_NO_LAZY_FETCH=1",
				"GIT_ALLOW_PROTOCOL=file:http:https:ssh:git"}}, ports.ExecHooks{})
		return out.Stdout, err == nil && !out.Truncated && out.ExitCode != nil && *out.ExitCode == 0
	}
	// Empty refmap and source-only refspecs bypass the remote's configured
	// destinations, including mirror mappings. Do not write FETCH_HEAD.
	fetch := []string{"fetch", "--quiet", "--no-tags", "--no-prune", "--no-recurse-submodules", "--no-auto-maintenance",
		"--no-write-commit-graph", "--no-write-fetch-head", "--refmap="}
	if _, ok := run(nil, append(fetch, "--", remote, string(oid))...); ok {
		return true
	}
	// Some servers only allow fetching advertised branch tips. Fetch those
	// by name so an ancestor needed for validation is also brought in.
	refs, ok := run(nil, "ls-remote", "--heads", "--", remote)
	if !ok {
		return false
	}
	var sources bytes.Buffer
	for line := range strings.Lines(string(refs)) {
		hash, ref, ok := strings.Cut(strings.TrimSuffix(line, "\n"), "\t")
		if !ok || !contract.ValidOID(ports.GitOID(hash)) || !strings.HasPrefix(ref, "refs/heads/") || strings.ContainsAny(ref, ":*\r\n\x00") {
			return false
		}
		sources.WriteString(ref + "\n")
	}
	if sources.Len() == 0 {
		return false
	}
	_, ok = run(sources.Bytes(), append(fetch, "--stdin", "--", remote)...)
	return ok
}
