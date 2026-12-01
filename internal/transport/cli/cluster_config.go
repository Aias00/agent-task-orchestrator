package cli

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/postgres"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/validate"
	"github.com/jackc/pgx/v5/pgxpool"
)

var clusterSecretName = regexp.MustCompile(`^ATO_CLUSTER_[A-Z0-9_]+$`)
var serverSecretName = regexp.MustCompile(`^ATO_SERVER_TOKEN_[A-Z0-9_]+$`)

func configuredSecret(name string, pattern *regexp.Regexp) string {
	v := os.Getenv(name)
	if !pattern.MatchString(name) || len(v) < 32 || len(v) > 4096 ||
		strings.IndexFunc(v, func(r rune) bool { return r < 33 || r > 126 }) >= 0 {
		return ""
	}
	return v
}

func readConfig(path string, dst any) error {
	bad := contract.Error(ports.ErrInvalidServerConfig, nil)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 65536 {
		return bad
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return bad
	}
	if _, err := validate.StrictObject(raw); err != nil {
		return bad
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return bad
	}
	return nil
}

type listenerPolicy struct {
	AllowedHosts   []string             `json:"allowed_hosts"`
	AllowedOrigins []string             `json:"allowed_origins"`
	MaxBodyBytes   int64                `json:"max_body_bytes"`
	InsightPricing ports.InsightPricing `json:"insight_pricing,omitempty"`
}

func (p listenerPolicy) boundary() (auth.Config, error) {
	bad := contract.Error(ports.ErrInvalidServerConfig, nil)
	cfg := auth.Config{AllowedHosts: map[string]bool{}, AllowedOrigins: map[string]bool{}, MaxBodyBytes: p.MaxBodyBytes}
	if !validInsightPricing(p.InsightPricing) {
		return cfg, bad
	}
	cfg.InsightPricing = p.InsightPricing
	if cfg.MaxBodyBytes == 0 {
		cfg.MaxBodyBytes = 1 << 20
	}
	if cfg.MaxBodyBytes < 1024 || cfg.MaxBodyBytes > 4<<20 || len(p.AllowedHosts) == 0 {
		return cfg, bad
	}
	for _, host := range p.AllowedHosts {
		if host == "" || strings.IndexFunc(host, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || strings.ContainsRune(".-[]:", r))
		}) >= 0 {
			return cfg, bad
		}
		cfg.AllowedHosts[host] = true
	}
	for _, origin := range p.AllowedOrigins {
		u, err := url.Parse(origin)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || !cfg.AllowedHosts[u.Host] ||
			u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery {
			return cfg, bad
		}
		cfg.AllowedOrigins[origin] = true
	}
	return cfg, nil
}

type controllerFile struct {
	listenerPolicy
	Cluster ports.ClusterID   `json:"cluster_id"`
	DSNEnv  string            `json:"dsn_env"`
	Stdio   ports.PrincipalID `json:"stdio_principal"`
	Lease   int               `json:"lease_seconds"`
	Nodes   map[ports.NodeID]struct {
		URL       string            `json:"url"`
		TokenEnv  string            `json:"token_env"`
		Repos     []ports.RepoAlias `json:"repositories"`
		Capacity  int               `json:"capacity"`
		AllowHTTP bool              `json:"allow_http"`
		CAFile    string            `json:"ca_file"`
	} `json:"nodes"`
	Principals map[ports.PrincipalID]struct {
<<<<<<< a76e21ecede43c219500009af236690055484bd0
		TokenEnv   string                             `json:"token_env"`
		Scopes     []ports.Scope                      `json:"scopes"`
		Grants     map[ports.NodeID][]ports.RepoAlias `json:"grants"`
		DSHSession ports.DSHSessionID                 `json:"dsh_session_id"`
=======
		TokenEnv string                             `json:"token_env"`
		Personal bool                               `json:"personal,omitempty"`
		Scopes   []ports.Scope                      `json:"scopes"`
		Grants   map[ports.NodeID][]ports.RepoAlias `json:"grants"`
>>>>>>> 054459d4de615f0830684f77f5bb2b5ed40a081c
	} `json:"principals"`
}

type controllerConfig struct {
	Store   *postgres.Store
	RPC     cluster.RPCClient
	Grants  map[ports.PrincipalID]cluster.PrincipalGrant
	Auth    auth.Config
	Lease   time.Duration
	Secrets []string
}

func loadController(ctx context.Context, path string) (controllerConfig, error) {
	var out controllerConfig
	var file controllerFile
	if err := readConfig(path, &file); err != nil {
		return out, err
	}
	bad := contract.Error(ports.ErrInvalidServerConfig, nil)
	dsn := os.Getenv(file.DSNEnv)
	if !contract.ValidAlias(string(file.Cluster)) || !clusterSecretName.MatchString(file.DSNEnv) || dsn == "" || len(file.Nodes) == 0 || len(file.Principals) == 0 {
		return out, bad
	}
	if file.Lease == 0 {
		file.Lease = 60
	}
	if file.Lease < 30 || file.Lease > 300 {
		return out, bad
	}
	cfg, err := file.listenerPolicy.boundary()
	if err != nil {
		return out, err
	}
	cfg.Principals = map[ports.PrincipalID]auth.Principal{}
	cfg.StdioPrincipal = file.Stdio
	seenTokens := map[ports.SHA256]bool{}
	dshSessions := map[ports.DSHSessionID]bool{}
	nodes := map[ports.NodeID]postgres.NodeConfig{}
	endpoints := map[ports.NodeID]cluster.NodeEndpoint{}
	policyNodes := map[ports.NodeID]any{}
	policyPrincipals := map[ports.PrincipalID]any{}
	grants := map[ports.PrincipalID]cluster.PrincipalGrant{}
	transport := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}, ForceAttemptHTTP2: true}
	transports := map[string]*http.Transport{}
	out.Secrets = []string{dsn}
	for id, node := range file.Nodes {
		token := configuredSecret(node.TokenEnv, clusterSecretName)
		digest := contract.SHA256([]byte(token))
		u, err := url.Parse(node.URL)
		if !contract.ValidAlias(string(id)) || token == "" || seenTokens[digest] || err != nil ||
			u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
			u.Scheme != "https" && !(node.AllowHTTP && u.Scheme == "http") || u.Path != "" && u.Path != "/" ||
			len(node.Repos) == 0 || node.Capacity < 1 || node.Capacity > 1024 {
			return out, bad
		}
		repos := slices.Clone(node.Repos)
		slices.Sort(repos)
		repos = slices.Compact(repos)
		for _, alias := range repos {
			if !contract.ValidAlias(string(alias)) {
				return out, bad
			}
		}
		if node.CAFile != "" {
			if !filepath.IsAbs(node.CAFile) || u.Scheme != "https" {
				return out, bad
			}
			cert, err := os.ReadFile(node.CAFile)
			if err != nil {
				return out, bad
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(cert) {
				return out, bad
			}
			if _, exists := transports[u.Host]; exists {
				return out, bad
			}
			t := transport.Clone()
			t.TLSClientConfig.RootCAs = pool
			transports[u.Host] = t
		}
		seenTokens[digest] = true
		target := strings.TrimSuffix(node.URL, "/")
		out.Secrets = append(out.Secrets, token)
		nodes[id] = postgres.NodeConfig{Capacity: node.Capacity, Repositories: repos, TokenSHA: digest}
		endpoints[id] = cluster.NodeEndpoint{URL: target, Token: token}
		policyNodes[id] = map[string]any{"url": target, "token_sha256": digest, "repositories": repos, "capacity": node.Capacity}
	}
	for id, raw := range file.Principals {
		token := configuredSecret(raw.TokenEnv, serverSecretName)
		digest := contract.SHA256([]byte(token))
		if !contract.ValidAlias(string(id)) || token == "" || seenTokens[digest] || len(raw.Grants) == 0 || len(raw.Scopes) == 0 {
			return out, bad
		}
		seenTokens[digest] = true
		out.Secrets = append(out.Secrets, token)
		scope := map[ports.Scope]bool{}
		scopes := slices.Clone(raw.Scopes)
		slices.Sort(scopes)
		scopes = slices.Compact(scopes)
		for _, key := range scopes {
			switch key {
			case ports.ScopeRead, ports.ScopeControl, ports.ScopeHuman, ports.ScopeMaintain:
				scope[key] = true
			default:
				return out, bad
			}
		}
		if raw.Personal && !scope[ports.ScopeRead] || !raw.Personal && scope[ports.ScopeHuman] && scope[ports.ScopeControl] {
			return out, bad
		}
		nodeGrants := map[ports.NodeID]map[ports.RepoAlias]bool{}
		policyGrants := map[ports.NodeID][]ports.RepoAlias{}
		visible := map[ports.RepoAlias]bool{}
		for node, aliases := range raw.Grants {
			known, ok := nodes[node]
			if !ok || len(aliases) == 0 {
				return out, bad
			}
			repos := slices.Clone(aliases)
			slices.Sort(repos)
			repos = slices.Compact(repos)
			group := map[ports.RepoAlias]bool{}
			for _, alias := range repos {
				if !slices.Contains(known.Repositories, alias) {
					return out, bad
				}
				group[alias], visible[alias] = true, true
			}
			nodeGrants[node], policyGrants[node] = group, repos
		}
		grants[id] = cluster.PrincipalGrant{Scopes: scope, Repositories: nodeGrants}
<<<<<<< a76e21ecede43c219500009af236690055484bd0
		p := auth.Principal{Name: id, Token: token, Scopes: scope, Repos: visible, Authority: ports.ClusterAuthority}
		if !registerDSHSession(&p, raw.DSHSession, dshSessions) {
			return out, bad
		}
		cfg.Principals[id] = p
		policyPrincipal := map[string]any{"grants": policyGrants, "scopes": scopes, "token_sha256": digest}
		if p.DSHSession != "" {
			policyPrincipal["dsh_session_id"] = p.DSHSession
		}
		policyPrincipals[id] = policyPrincipal
=======
		cfg.Principals[id] = auth.Principal{Name: id, Token: token, Personal: raw.Personal, Scopes: scope, Repos: visible, Authority: ports.ClusterAuthority}
		policyPrincipals[id] = map[string]any{"grants": policyGrants, "scopes": scopes, "token_sha256": digest}
>>>>>>> 054459d4de615f0830684f77f5bb2b5ed40a081c
	}
	if cfg.StdioPrincipal != "" && cfg.Principals[cfg.StdioPrincipal].Name == "" {
		return out, bad
	}
	policy, err := contract.Encode(map[string]any{"nodes": policyNodes, "principals": policyPrincipals})
	if err != nil {
		return out, err
	}
	policy, err = contract.CanonicalJSON(policy)
	if err != nil {
		return out, err
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return out, bad
	}
	out.Store = &postgres.Store{Pool: pool, Cluster: file.Cluster, PolicySHA: contract.SHA256(policy), Policy: policy, Nodes: nodes, Codec: contract.Codec{}}
	out.Auth, out.Grants, out.Lease = cfg, grants, time.Duration(file.Lease)*time.Second
	out.RPC = cluster.RPCClient{Cluster: file.Cluster, Endpoints: endpoints, HTTP: &http.Client{Transport: nodeTransport{fallback: transport, custom: transports}}}
	return out, nil
}

type nodeTransport struct {
	fallback *http.Transport
	custom   map[string]*http.Transport
}

func (t nodeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if tr := t.custom[r.URL.Host]; tr != nil {
		return tr.RoundTrip(r)
	}
	return t.fallback.RoundTrip(r)
}
