package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type AutoFetchPolicy struct {
	Enabled        bool              `json:"enabled"`
	Repositories   []ports.RepoAlias `json:"repositories,omitempty"`
	Remote         string            `json:"remote,omitempty"`
	TimeoutSeconds *int              `json:"timeout_seconds,omitempty"`
}

// An explicit policy keeps the repository allowlist, including an empty one.
func (p *AutoFetchPolicy) UnmarshalJSON(data []byte) error {
	type policy AutoFetchPolicy
	var decoded policy
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&decoded); err != nil {
		return err
	}
	if decoded.Repositories == nil {
		decoded.Repositories = []ports.RepoAlias{}
	}
	*p = AutoFetchPolicy(decoded)
	return nil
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
	if !p.Enabled && p.Repositories == nil && p.Remote == "" && p.TimeoutSeconds == nil {
		return true
	}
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
	if request.Source.Node != nil && n.autoFetchPolicy(request.Source.RepoAlias).enabled(request.Source.RepoAlias) {
		var missingRemoteBranch bool
		source, err := contract.ResolveNodeSource(request.Source, func(ref string) ports.GitOID {
			if oid := ports.GitOID(ref); contract.ValidOID(oid) && commitAt(ctx, request.Repository, ref) == oid {
				return oid
			}
			oid, missing := n.fetchNodeBase(ctx, request.Repository, ref)
			missingRemoteBranch = missing
			return oid
		})
		if err != nil {
			var zero T
			return zero, err
		}
		if missingRemoteBranch {
			var zero T
			return zero, contract.Error(ports.ErrBaseCommitUnavailable, nil)
		}
		request.Source = source
	}
	return normalize(ctx, request)
}

func (n *Node) fetchNodeBase(ctx context.Context, repo ports.Repository, ref string) (ports.GitOID, bool) {
	ctx, cancel := context.WithTimeout(ctx, n.autoFetchPolicy(repo.Alias).timeout())
	defer cancel()
	lock, _ := n.fetchLocks.LoadOrStore(repo.Key, make(chan struct{}, 1))
	slot := lock.(chan struct{})
	select {
	case slot <- struct{}{}:
		defer func() { <-slot }()
	case <-ctx.Done():
		return "", false
	}
	if verifyRepository(ctx, repo) != nil {
		return "", false
	}
	// Another validator may already have fetched this commit.
	oid := ports.GitOID(ref)
	if contract.ValidOID(oid) && commitAt(ctx, repo, ref) == oid {
		return oid, false
	}
	remote := n.autoFetchPolicy(repo.Alias).remote()
	// An unknown remote argument to fetch can be interpreted as a local path.
	if url, err := bundleGitText(ctx, repo.Root, "--git-dir="+string(repo.Key), "config", "--get", "remote."+remote+".url"); err != nil || url == "" {
		return "", false
	}
	var fetched ports.GitOID
	var missing bool
	if _, configured := n.Repositories[repo.Alias]; configured {
		fetched, missing = gitops.FetchNodeBase(ctx, repo, remote, ref, platform.Executor{})
	} else {
		fetched, missing = gitops.FetchManagedNodeBase(ctx, repo, ref, platform.Executor{})
	}
	if fetched == "" {
		return "", missing
	}
	commit := commitAt(ctx, repo, string(fetched))
	if contract.ValidOID(oid) && commit != oid {
		return "", false
	}
	return commit, false
}
