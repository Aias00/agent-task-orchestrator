package cli

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/credential"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/postgres"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/validate"
	"github.com/jackc/pgx/v5/pgxpool"
)

var clusterSecretName = regexp.MustCompile(`^` + credential.ClusterSecretEnvNamePattern + `$`)
var serverSecretName = regexp.MustCompile(`^` + credential.ServerTokenEnvNamePattern + `$`)

func configuredSecret(name string, pattern *regexp.Regexp) string {
	if !pattern.MatchString(name) {
		return ""
	}
	return validSecret(os.Getenv(name))
}

func validSecret(v string) string {
	if len(v) < 32 || len(v) > 4096 ||
		strings.IndexFunc(v, func(r rune) bool { return r < 33 || r > 126 }) >= 0 {
		return ""
	}
	return v
}

func readRegularFileLimited(path string, maxBytes int64) ([]byte, error) {
	// Nonblocking open avoids hanging reload/shutdown if path points to a FIFO.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return platform.ReadRegular(f, maxBytes)
}

func readConfig(path string, dst any) error {
	bad := contract.Error(ports.ErrInvalidServerConfig, nil)
	raw, err := platform.ReadRegularFile(path, 65536)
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
	ExecutionBoardEnabled bool                 `json:"execution_board_enabled,omitempty"`
	ExecutionBoardActions bool                 `json:"execution_board_actions,omitempty"`
	AllowedHosts          []string             `json:"allowed_hosts"`
	AllowedOrigins        []string             `json:"allowed_origins"`
	TrustedProxies        []string             `json:"trusted_proxies,omitempty"`
	MaxBodyBytes          int64                `json:"max_body_bytes"`
	InsightPricing        ports.InsightPricing `json:"insight_pricing,omitempty"`
}

func parseTrustedProxies(entries []string) ([]netip.Prefix, bool, bool) {
	if len(entries) > 64 {
		return nil, false, false
	}
	var prefixes []netip.Prefix
	trustUnix := false
	for _, raw := range entries {
		entry := strings.TrimSpace(raw)
		if entry == "" {
			return nil, false, false
		}
		if entry == "unix" {
			trustUnix = true
			continue
		}
		if strings.Contains(entry, "/") {
			p, err := netip.ParsePrefix(entry)
			if err != nil {
				return nil, false, false
			}
			addr := p.Addr().Unmap()
			bits := p.Bits()
			if p.Addr().Is4In6() {
				bits -= 96
				if bits < 0 {
					return nil, false, false
				}
			}
			prefixes = append(prefixes, netip.PrefixFrom(addr, bits).Masked())
			continue
		}
		addr, err := netip.ParseAddr(entry)
		if err != nil {
			return nil, false, false
		}
		addr = addr.Unmap()
		prefixes = append(prefixes, netip.PrefixFrom(addr, addr.BitLen()))
	}
	return prefixes, trustUnix, true
}

func (p listenerPolicy) boundary() (auth.Config, error) {
	bad := contract.Error(ports.ErrInvalidServerConfig, nil)
	cfg := auth.Config{AllowedHosts: map[string]bool{}, AllowedOrigins: map[string]bool{}, MaxBodyBytes: p.MaxBodyBytes}
	if !validInsightPricing(p.InsightPricing) {
		return cfg, bad
	}
	cfg.InsightPricing = p.InsightPricing
	cfg.ExecutionBoardEnabled = p.ExecutionBoardEnabled
	cfg.ExecutionBoardActions = p.ExecutionBoardActions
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
	prefixes, trustUnix, ok := parseTrustedProxies(p.TrustedProxies)
	if !ok {
		return cfg, bad
	}
	cfg.TrustedProxies = prefixes
	cfg.TrustUnixSocketProxy = trustUnix
	return cfg, nil
}

type controllerFile struct {
	listenerPolicy
	Cluster    ports.ClusterID   `json:"cluster_id"`
	DSNEnv     string            `json:"dsn_env"`
	SQLitePath string            `json:"sqlite_path,omitempty"`
	Stdio      ports.PrincipalID `json:"stdio_principal"`
	Lease      int               `json:"lease_seconds"`
	Nodes      map[ports.NodeID]struct {
		URL       string            `json:"url"`
		TokenEnv  string            `json:"token_env"`
		Repos     []ports.RepoAlias `json:"repositories"`
		Capacity  int               `json:"capacity"`
		AllowHTTP bool              `json:"allow_http"`
		CAFile    string            `json:"ca_file"`
	} `json:"nodes"`
	Principals map[ports.PrincipalID]struct {
		TokenEnv              string                                 `json:"token_env"`
		TokenFile             string                                 `json:"token_file,omitempty"`
		NotificationTargets   map[ports.NotificationChannel][]string `json:"notification_targets,omitempty"`
		FeishuOperator        ports.PrincipalID                      `json:"feishu_operator,omitempty"`
		FeishuFollowupTargets []string                               `json:"feishu_followup_targets,omitempty"`
		Personal              bool                                   `json:"personal,omitempty"`
		Scopes                []ports.Scope                          `json:"scopes"`
		ToolProfile           string                                 `json:"tool_profile,omitempty"`
		WorkerMaintenance     []ports.NodeID                         `json:"worker_maintenance_nodes,omitempty"`
		ManagedNodes          []ports.NodeID                         `json:"managed_repository_nodes,omitempty"`
		Grants                map[ports.NodeID][]ports.RepoAlias     `json:"grants"`
		DSHSession            ports.DSHSessionID                     `json:"dsh_session_id"`
	} `json:"principals"`
}

type controllerAuthority interface {
	cluster.ServiceAuthority
	cluster.ParentSchedulerAuthority
	record.ParentNoticeStore
	record.ParentProgressStore
	AcquireParentObserver(context.Context) (func(), error)
	cluster.ParentIndex
	Initialize(context.Context) (ports.HealthView, error)
}

type controllerConfig struct {
	Authority controllerAuthority
	Local     *sqlite.Controller
	controllerSettings
	Store *postgres.Store
}

type controllerSettings struct {
	Cluster    ports.ClusterID
	SQLitePath string
	DSN        string
	Nodes      map[ports.NodeID]postgres.NodeConfig
	NodeCAs    map[string]ports.SHA256
	Policy     []byte
	RPC        cluster.RPCClient
	Grants     map[ports.PrincipalID]cluster.PrincipalGrant
	Auth       auth.Config
	Lease      time.Duration
	Secrets    []string
}

func loadController(ctx context.Context, path string) (controllerConfig, error) {
	settings, err := readControllerSettings(path, "")
	if err != nil {
		return controllerConfig{}, err
	}
	if settings.SQLitePath != "" {
		local := &sqlite.Controller{Cluster: settings.Cluster, Path: settings.SQLitePath, Policy: settings.Policy, Codec: contract.Codec{}}
		return controllerConfig{controllerSettings: settings, Local: local, Authority: local}, nil
	}
	pool, err := pgxpool.New(ctx, settings.DSN)
	if err != nil {
		return controllerConfig{}, contract.Error(ports.ErrInvalidServerConfig, nil)
	}
	store := &postgres.Store{Pool: pool, Cluster: settings.Cluster, PolicySHA: contract.SHA256(settings.Policy),
		Policy: settings.Policy, Nodes: settings.Nodes, Codec: contract.Codec{}}
	return controllerConfig{controllerSettings: settings, Authority: store, Store: store}, nil
}

func reloadControllerSettings(ctx context.Context, path string, expectedCluster ports.ClusterID) (controllerSettings, error) {
	if err := ctx.Err(); err != nil {
		return controllerSettings{}, err
	}
	if expectedCluster == "" {
		return controllerSettings{}, contract.Error(ports.ErrInvalidServerConfig, nil)
	}
	settings, err := readControllerSettings(path, expectedCluster)
	if err != nil {
		return controllerSettings{}, err
	}
	if settings.SQLitePath != "" {
		return settings, nil
	}
	if _, err := pgxpool.ParseConfig(settings.DSN); err != nil {
		return controllerSettings{}, contract.Error(ports.ErrInvalidServerConfig, nil)
	}
	return settings, nil
}

func readControllerSettings(path string, expectedCluster ports.ClusterID) (controllerSettings, error) {
	var out controllerSettings
	var file controllerFile
	if err := readConfig(path, &file); err != nil {
		return out, err
	}
	bad := contract.Error(ports.ErrInvalidServerConfig, nil)
	var dsn string
	if file.SQLitePath != "" {
		if file.DSNEnv != "" || !filepath.IsAbs(file.SQLitePath) || filepath.Clean(file.SQLitePath) != file.SQLitePath {
			return out, bad
		}
		out.SQLitePath = file.SQLitePath
	} else {
		if !clusterSecretName.MatchString(file.DSNEnv) {
			return out, bad
		}
		dsn = os.Getenv(file.DSNEnv)
		if dsn == "" {
			return out, bad
		}
	}
	if !contract.ValidAlias(string(file.Cluster)) || len(file.Nodes) == 0 || len(file.Principals) == 0 {
		return out, bad
	}
	if expectedCluster != "" && file.Cluster != expectedCluster {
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
	caDigests := map[string]ports.SHA256{}
	if dsn != "" {
		out.Secrets = []string{dsn}
	}
	for id, node := range file.Nodes {
		token := configuredSecret(node.TokenEnv, clusterSecretName)
		digest := contract.SHA256([]byte(token))
		u, err := url.Parse(node.URL)
		if !contract.ValidAlias(string(id)) || token == "" || seenTokens[digest] || err != nil ||
			u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
			u.Scheme != "https" && !(node.AllowHTTP && u.Scheme == "http") || u.Path != "" && u.Path != "/" ||
			node.Capacity < 1 || node.Capacity > 1024 {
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
			cert, err := readRegularFileLimited(node.CAFile, 1<<20)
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
			caDigests[u.Host] = contract.SHA256(cert)
		}
		seenTokens[digest] = true
		target := strings.TrimSuffix(node.URL, "/")
		out.Secrets = append(out.Secrets, token)
		nodes[id] = postgres.NodeConfig{Capacity: node.Capacity, Repositories: repos, TokenSHA: digest}
		endpoints[id] = cluster.NodeEndpoint{URL: target, Token: token}
		policyNodes[id] = map[string]any{"url": target, "token_sha256": digest, "repositories": repos, "capacity": node.Capacity}
	}
	for id, raw := range file.Principals {
		token := configuredPrincipalSecret(raw.TokenEnv, raw.TokenFile)
		digest := contract.SHA256([]byte(token))
		if !contract.ValidAlias(string(id)) || token == "" || seenTokens[digest] || len(raw.Grants) == 0 && len(raw.ManagedNodes) == 0 && len(raw.WorkerMaintenance) == 0 || len(raw.Scopes) == 0 {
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
		managed := map[ports.NodeID]bool{}
		for _, id := range raw.ManagedNodes {
			if _, ok := nodes[id]; !ok || !scope[ports.ScopeMaintain] || managed[id] {
				return out, bad
			}
			managed[id] = true
		}
		workers := map[ports.NodeID]bool{}
		for _, node := range raw.WorkerMaintenance {
			if _, ok := nodes[node]; !ok || !scope[ports.ScopeMaintain] || workers[node] {
				return out, bad
			}
			workers[node] = true
		}
		if !auth.ValidToolProfile(raw.ToolProfile) {
			return out, bad
		}
		grants[id] = cluster.PrincipalGrant{Scopes: scope, Repositories: nodeGrants, ManagedNodes: managed, WorkerMaintenanceNodes: workers}
		p := auth.Principal{Name: id, Token: token, Personal: raw.Personal, Scopes: scope, ToolProfile: raw.ToolProfile, Repos: visible, Authority: ports.ClusterAuthority}
		if !configureNotificationTargets(&p, raw.NotificationTargets) || !configureFeishuFollowup(&p, raw.FeishuOperator, raw.FeishuFollowupTargets) || !registerDSHSession(&p, raw.DSHSession, dshSessions) {
			return out, bad
		}
		cfg.Principals[id] = p
		policyPrincipal := map[string]any{"grants": policyGrants, "scopes": scopes, "token_sha256": digest}
		if len(managed) > 0 {
			policyPrincipal["managed_repository_nodes"] = managed
		}
		if len(workers) > 0 {
			policyPrincipal["worker_maintenance_nodes"] = workers
		}
		// Pin private destination enrollment to the controller policy
		// revision without publishing the addresses in the policy document.
		if targets := p.NotificationTargets[ports.ChannelCodex]; len(targets) != 0 {
			digests := make([]ports.SHA256, 0, len(targets))
			for _, target := range targets {
				digests = append(digests, contract.SHA256([]byte(strings.ToLower(target))))
			}
			slices.Sort(digests)
			policyPrincipal["codex_target_sha256"] = digests
		}
		if p.DSHSession != "" {
			policyPrincipal["dsh_session_id"] = p.DSHSession
		}
		if p.ToolProfile != "" {
			policyPrincipal["tool_profile"] = p.ToolProfile
		}
		if p.Personal {
			policyPrincipal["personal"] = true
		}
		policyPrincipals[id] = policyPrincipal
	}
	for _, p := range cfg.Principals {
		if p.FeishuOperator != "" && !cfg.Principals[p.FeishuOperator].Personal {
			return out, bad
		}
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
	out.Cluster, out.DSN, out.Nodes, out.NodeCAs, out.Policy = file.Cluster, dsn, nodes, caDigests, policy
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

func (cfg controllerConfig) close() {
	if cfg.Local != nil {
		_ = cfg.Local.Close()
		return
	}
	cfg.Store.Pool.Close()
}

func (cfg controllerConfig) nodeBackend() cluster.NodeAuthorityBackend {
	if cfg.Local != nil {
		return cfg.Local
	}
	return host.WrapPostgresNodeAuthority(cfg.Store)
}

func (cfg controllerConfig) ingress() ports.IngressStore {
	if cfg.Local != nil {
		return cfg.Local.Ingress()
	}
	return cfg.Store
}
