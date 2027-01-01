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
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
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
	s.HeadCommit = commitAt(ctx, repo, "HEAD")
	s.RemoteHeadCommit = commitAt(ctx, repo, "refs/remotes/"+p.remote()+"/HEAD")
	if s.HeadCommit == "" || s.RemoteHeadCommit == "" {
		s.Error = ports.ErrBaseCommitUnavailable
	}
	return s
}

func normalizeWithFetch[T any](ctx context.Context, n *Node, request ports.SpecNormalization, normalize func(context.Context, ports.SpecNormalization) (T, error)) (value T, err error) {
	var outcome string
	fetch := func(ref string) (ports.GitOID, bool) {
		var commit ports.GitOID
		var missing bool
		commit, missing, outcome = n.fetchNodeBase(ctx, request.Repository, ref)
		return commit, missing
	}
	// A fallback fetch of advertised tips can succeed without the requested
	// object. Use the existing normalization result, never an extra Git probe.
	defer func() {
		if outcome == "" {
			return
		}
		if _, ok := n.Repositories[request.Repository.Alias]; !ok {
			return
		}
		if outcome == "fetched" && err != nil {
			outcome = "unverified"
			if ports.Is(err, ports.ErrBaseCommitUnavailable) {
				outcome = "base_unavailable"
			}
		}
		n.recordBaseFetch(request.Repository.Alias, outcome)
	}()
	if request.Source.Node != nil && n.autoFetchPolicy(request.Source.RepoAlias).enabled(request.Source.RepoAlias) {
		var missingRemoteBranch bool
		var localCommit string
		source, err := contract.ResolveNodeSource(request.Source, func(ref string) ports.GitOID {
			if contract.ValidOID(ports.GitOID(ref)) {
				localCommit = ref
				return ""
			}
			oid, missing := fetch(ref)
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
		// A pinned commit is normally local. Only fetch on a failed read;
		// branch selectors still refresh from the configured remote first.
		if localCommit != "" {
			result, err := normalize(ctx, request)
			if !ports.Is(err, ports.ErrBaseCommitUnavailable) || ctx.Err() != nil {
				return result, err
			}
			if fetched, _ := fetch(localCommit); fetched == "" {
				return result, err
			}
		}
	}
	return normalize(ctx, request)
}

// Store only the last completed attempt per configured repository. Do not
// disclose task-specific revisions, remote addresses or process output.
func (n *Node) recordBaseFetch(alias ports.RepoAlias, result string) {
	n.baseFetchMu.Lock()
	defer n.baseFetchMu.Unlock()
	if n.baseFetches == nil {
		n.baseFetches = make(map[ports.RepoAlias]ports.BaseFetchObservation)
	}
	at := time.Now().UTC()
	success := n.baseFetches[alias].LastSuccess
	if success != nil && success.After(at) {
		success = nil
	}
	if result == "fetched" {
		success = &at
	}
	n.baseFetches[alias] = ports.BaseFetchObservation{Result: result, At: at, LastSuccess: success}
}

func (n *Node) LastBaseFetch(alias ports.RepoAlias) *ports.BaseFetchObservation {
	n.baseFetchMu.Lock()
	defer n.baseFetchMu.Unlock()
	observation, ok := n.baseFetches[alias]
	if !ok {
		return nil
	}
	if observation.LastSuccess != nil {
		observation.LastSuccess = new(*observation.LastSuccess)
	}
	return &observation
}

func (n *Node) fetchNodeBase(ctx context.Context, repo ports.Repository, ref string) (ports.GitOID, bool, string) {
	ctx, cancel := context.WithTimeout(ctx, n.autoFetchPolicy(repo.Alias).timeout())
	defer cancel()
	lock, _ := n.fetchLocks.LoadOrStore(repo.Key, make(chan struct{}, 1))
	slot := lock.(chan struct{})
	select {
	case slot <- struct{}{}:
		defer func() { <-slot }()
	case <-ctx.Done():
		return "", false, ""
	}
	remote := n.autoFetchPolicy(repo.Alias).remote()
	var commit ports.GitOID
	var missing bool
	result := "fetch_failed"
	// An unknown remote argument to fetch can be interpreted as a local path.
	if url, err := bundleGitText(ctx, repo.Root, "--git-dir="+string(repo.Key), "config", "--get", "remote."+remote+".url"); err != nil || url == "" {
		result = "remote_unconfigured"
	} else if _, configured := n.Repositories[repo.Alias]; configured {
		commit, missing = gitops.FetchNodeBase(ctx, repo, remote, ref, platform.Executor{})
	} else {
		commit, missing = gitops.FetchManagedNodeBase(ctx, repo, ref, platform.Executor{})
	}
	switch {
	case commit != "":
		result = "fetched"
	case missing:
		result = "ref_missing"
	case ctx.Err() == context.DeadlineExceeded:
		result = "timeout"
	case ctx.Err() != nil:
		result = "cancelled"
	}
	return commit, missing, result
}
