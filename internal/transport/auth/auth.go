// Package auth resolves principals, scopes, and HTTP request boundaries.
package auth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"net/netip"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

const (
	// ToolProfileDefault preserves the principal's configured scope surface.
	ToolProfileDefault = ""
	// ToolProfileRouter physically strips execution-mutating and maintenance
	// tools from persistent router/coordinator principals, leaving only
	// read/inspect/preflight/submit/brief/goal capabilities.
	ToolProfileRouter = "router"
)

// ValidToolProfile reports whether profile is an accepted principal tool profile.
func ValidToolProfile(profile string) bool {
	return profile == ToolProfileDefault || profile == ToolProfileRouter
}

// RouterAllowedOperation defines the strict operation allowlist for
// ToolProfileRouter principals.
func RouterAllowedOperation(op ports.Operation) bool {
	switch op {
	case ports.OpRepositories, ports.OpNodes, ports.OpList, ports.OpActivity,
		ports.OpStatus, ports.OpTaskSurface, ports.OpDiff, ports.OpReviews,
		ports.OpTrace, ports.OpInputList, ports.OpReceipts, ports.OpInbox,
		ports.OpActionItems, ports.OpEvidence, ports.OpBinding,
		ports.OpArtifact, ports.OpArtifactRead,
		ports.OpTaskBrief, ports.OpTaskChanges, ports.OpTaskEvent, ports.OpTaskGoal,
		ports.OpWorktreeFacts,
		ports.OpValidate, ports.OpSubmit:
		return true
	default:
		return false
	}
}

// TaskSources belongs to one authenticated standalone principal. Each
// controller independently checks its token and the same principal name.
type TaskSources struct {
	Local    string
	Clusters []TaskCluster
}

type TaskCluster struct {
	ID     string
	Origin string
	Token  string       `json:"-"`
	Client *http.Client `json:"-"`
}

// Principal carries configured credentials and grants for one actor.
type Principal struct {
	// NodeGrants adds explicit execution-site grants to a desktop principal.
	// Local repository configuration never implies access to a peer.
	NodeGrants            map[ports.NodeID][]ports.RepoAlias `json:"-"`
	TaskSources           *TaskSources                       `json:"-"`
	Name                  ports.PrincipalID
	Token                 string
	Scopes                map[ports.Scope]bool
	ToolProfile           string
	Repos                 map[ports.RepoAlias]bool
	WorktreeRepos         map[ports.RepoAlias]bool
	WorkspaceOwners       map[ports.PrincipalID]bool
	TaskWorkspaces        bool
	Authority             ports.Authority
	DSHSession            ports.DSHSessionID
	LocalMaintenance      bool // Opt in to standalone task maintenance over authenticated REST.
	NotificationTargets   map[ports.NotificationChannel][]string
	FeishuOperator        ports.PrincipalID
	FeishuFollowupTargets []string
	Personal              bool // Explicitly enrolled for browser sign-in.
	tokenDigest           [sha256.Size]byte
	hasTokenDigest        bool
}

// HasScope reports whether the principal may invoke operations in a scope.
func (p Principal) HasScope(op ports.Operation) bool {
	if !catalog.AllowsScope(p.Authority, op, p.Scopes) {
		return false
	}
	if p.ToolProfile == ToolProfileRouter {
		return RouterAllowedOperation(op)
	}
	return true
}

// GitHubConfig holds the service-wide GitHub token and repository bindings.
type GitHubConfig struct {
	Token    string
	Bindings map[ports.RepoAlias]string
}

// Config is the on-disk server configuration consumed by REST/MCP listeners.
type Config struct {
	ExecutionBoardEnabled bool
	ExecutionBoardActions bool
	generation            uint64
	StdioPrincipal        ports.PrincipalID
	CredentialNames       []string
	AllowedHosts          map[string]bool
	AllowedOrigins        map[string]bool
	TrustedProxies        []netip.Prefix
	TrustUnixSocketProxy  bool
	MaxBodyBytes          int64
	Principals            map[ports.PrincipalID]Principal
	Repositories          map[ports.RepoAlias]ports.Repository
	InsightPricing        ports.InsightPricing
	GitHub                GitHubConfig
	protectedTokens       map[string]struct{}
}

// LocalCaller is the trusted OS operator used by the local CLI.
func LocalCaller() ports.Caller {
	return ports.Caller{Principal: "@local", Origin: ports.OriginCLI, Authority: ports.LocalAuthority}
}

// NetworkCaller builds a caller from an authenticated principal and origin.
func NetworkCaller(p Principal, origin ports.Origin, authority ports.Authority) ports.Caller {
	c := ports.Caller{Principal: p.Name, Origin: origin, Authority: authority}
	if origin == ports.OriginMCP && p.DSHSession.Valid() && p.HasScope(ports.OpStatus) && p.HasScope(ports.OpSubmit) {
		c.DSHSession = p.DSHSession
	}
	return c
}

// AuthenticateBearer resolves a principal from an Authorization header value.
func (c *Config) AuthenticateBearer(header string) (Principal, error) {
	if header == "" {
		return Principal{}, &ports.APIError{Code: ports.ErrAuthRequired, Message: envelope.DefaultMessage(ports.ErrAuthRequired)}
	}
	const prefix = "Bearer "
	if !strings.HasPrefix(header, prefix) {
		return Principal{}, &ports.APIError{Code: ports.ErrAuthRequired, Message: envelope.DefaultMessage(ports.ErrAuthRequired)}
	}
	token := header[len(prefix):]
	if len(token) == 0 || len(token) > 4096 {
		return Principal{}, &ports.APIError{Code: ports.ErrAuthRequired}
	}
	if p, matched := matchBearerDigest(c.Principals, sha256.Sum256([]byte(token)), subtle.ConstantTimeCompare); matched {
		return p, nil
	}
	return Principal{}, &ports.APIError{Code: ports.ErrAuthRequired, Message: envelope.DefaultMessage(ports.ErrAuthRequired)}
}

func matchBearerDigest(principals map[ports.PrincipalID]Principal, received [sha256.Size]byte, compare func([]byte, []byte) int) (Principal, bool) {
	var matched Principal
	found := false
	for _, p := range principals {
		expected := p.tokenDigest
		if !p.hasTokenDigest {
			expected = sha256.Sum256([]byte(p.Token))
		}
		if compare(received[:], expected[:]) == 1 {
			matched, found = p, true
		}
	}
	return matched, found
}

type configContextKey struct{}

// WithConfig pins a read-only configuration to an HTTP request.
func WithConfig(ctx context.Context, cfg Config) context.Context {
	return context.WithValue(ctx, configContextKey{}, cfg)
}

// ConfigFromContext returns the configuration pinned to the request, if any.
func ConfigFromContext(ctx context.Context) (Config, bool) {
	cfg, ok := ctx.Value(configContextKey{}).(Config)
	return cfg, ok
}

// Boundary enforces Host/Origin/header policy before handing the request to handlers.
type Boundary struct {
	Config       Config
	ConfigSource func() Config
	Handler      http.Handler
	Reject       func(*http.Request, Principal, envelope.Result) envelope.Result
}

func (b *Boundary) currentConfig() Config {
	if b.ConfigSource != nil {
		return b.ConfigSource()
	}
	return b.Config
}

func (b *Boundary) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	cfg := b.currentConfig()
	r = r.WithContext(WithConfig(r.Context(), cfg))
	deny := func(p Principal, res envelope.Result) {
		if b.Reject != nil {
			res = b.Reject(r, p, res)
		}
		envelope.WriteHTTP(w, res, 0)
	}
	headers := map[string]string{}
	for k, vals := range r.Header {
		kl := strings.ToLower(k)
		if kl != "host" && kl != "origin" && kl != "authorization" && kl != "content-length" &&
			kl != "idempotency-key" && kl != "content-type" {
			continue
		}
		if len(vals) > 1 {
			deny(Principal{}, envelope.Fail(ports.ErrUsage, "", nil))
			return
		}
		if len(vals) == 1 {
			headers[kl] = vals[0]
		}
	}
	host := strings.ToLower(r.Host)
	if !cfg.AllowedHosts[host] {
		deny(Principal{}, envelope.Fail(ports.ErrForbidden, "", nil))
		return
	}
	if origin := headers["origin"]; origin != "" && !cfg.AllowedOrigins[origin] {
		deny(Principal{}, envelope.Fail(ports.ErrForbidden, "", nil))
		return
	}
	principal, err := cfg.AuthenticateBearer(headers["authorization"])
	if err != nil {
		deny(Principal{}, envelope.FromError(err))
		return
	}
	if cfg.MaxBodyBytes > 0 && r.ContentLength > cfg.MaxBodyBytes {
		deny(principal, envelope.Fail(ports.ErrBodyTooLarge, "", nil))
		return
	}
	r = r.WithContext(withPrincipal(r.Context(), principal))
	b.Handler.ServeHTTP(w, r)
}

type liveConfigKey struct{}

// WithLiveConfig makes policy changes observable during an authority request.
func WithLiveConfig(ctx context.Context, current func() Config) context.Context {
	return context.WithValue(ctx, liveConfigKey{}, current)
}

// PolicyCurrent checks the pinned policy against the active listener, if any.
func PolicyCurrent(ctx context.Context) bool {
	current, ok := ctx.Value(liveConfigKey{}).(func() Config)
	pinned, pinnedOK := ConfigFromContext(ctx)
	return !ok || pinnedOK && pinned.Generation() == current().Generation()
}

// WithSourceControl marks a routed write so admission checks live policy.
func WithSourceControl(ctx context.Context) context.Context {
	return contract.WithWritePolicy(ctx, PolicyCurrent)
}
