package cli

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/postgres"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	"github.com/jackc/pgx/v5/pgxpool"
)

type nodeFile struct {
	BudgetControllerURL string `json:"budget_controller_url,omitempty"`
	BudgetAllowHTTP     bool   `json:"budget_allow_http,omitempty"`
	BudgetCAFile        string `json:"budget_ca_file,omitempty"`
	listenerPolicy
	AutoFetch     cluster.AutoFetchPolicy    `json:"auto_fetch,omitzero"`
	Cluster       ports.ClusterID            `json:"cluster_id"`
	Node          ports.NodeID               `json:"node_id"`
	DSNEnv        string                     `json:"dsn_env,omitempty"`
	ControllerURL string                     `json:"controller_url,omitempty"`
	AllowHTTP     bool                       `json:"allow_http,omitempty"`
	CAFile        string                     `json:"ca_file,omitempty"`
	TokenEnv      string                     `json:"token_env"`
	Capacity      int                        `json:"capacity"`
	ManagedRoot   string                     `json:"managed_repository_root,omitempty"`
	Repositories  map[ports.RepoAlias]string `json:"repositories"`
}

func loadNode(ctx context.Context, path string) (host.NodeConfig, error) {
	var out host.NodeConfig
	var file nodeFile
	if err := readConfig(path, &file); err != nil {
		return out, err
	}
	bad := contract.Error(ports.ErrInvalidServerConfig, nil)
	token := configuredSecret(file.TokenEnv, clusterSecretName)
	if !filepath.IsAbs(os.Getenv("ATO_HOME")) || !filepath.IsAbs(os.Getenv("CODEX_HOME")) ||
		!contract.ValidAlias(string(file.Cluster)) || !contract.ValidAlias(string(file.Node)) ||
		(file.DSNEnv == "") == (file.ControllerURL == "") || token == "" ||
		file.Capacity < 1 || file.Capacity > 1024 || len(file.Repositories) == 0 && file.ManagedRoot == "" {
		return out, bad
	}
	if file.BudgetControllerURL == "" && (file.BudgetAllowHTTP || file.BudgetCAFile != "") || file.BudgetControllerURL != "" && file.DSNEnv == "" {
		return out, bad
	}
	var dsn string
	if file.DSNEnv != "" {
		if !clusterSecretName.MatchString(file.DSNEnv) || file.AllowHTTP || file.CAFile != "" {
			return out, bad
		}
		dsn = os.Getenv(file.DSNEnv)
		if dsn == "" {
			return out, bad
		}
	}
	boundary, err := file.listenerPolicy.boundary()
	if err != nil {
		return out, err
	}
	codec := contract.Codec{Exec: platform.Executor{}, ATOHome: os.Getenv("ATO_HOME")}
	boundary.Repositories = map[ports.RepoAlias]ports.Repository{}
	roots := map[string]bool{}
	for alias, root := range file.Repositories {
		if !contract.ValidAlias(string(alias)) || !filepath.IsAbs(root) {
			return out, bad
		}
		repo, err := codec.ResolveRepository(ctx, root)
		if err != nil || roots[repo.Root] {
			return out, bad
		}
		roots[repo.Root] = true
		repo.Alias = alias
		boundary.Repositories[alias] = repo
	}
	if err := file.AutoFetch.Validate(boundary.Repositories); err != nil {
		return out, err
	}
	boundary.CredentialNames = []string{file.TokenEnv}
	boundary.Principals = map[ports.PrincipalID]auth.Principal{"controller": {Name: "controller", Token: token, Authority: ports.ClusterAuthority}}
	if file.ControllerURL != "" {
		authority, err := cluster.NewNodeProxyClient(cluster.NodeProxyClientConfig{
			Cluster: file.Cluster, Node: file.Node, ControllerURL: file.ControllerURL, Token: token, AllowHTTP: file.AllowHTTP, CAFile: file.CAFile,
		})
		if err != nil {
			return out, err
		}
		return host.NodeConfig{Backend: authority, ID: file.Node, Token: token, Capacity: file.Capacity, Boundary: boundary, AutoFetch: file.AutoFetch, ManagedRoot: file.ManagedRoot}, nil
	}
	var proxy *cluster.NodeProxyClient
	if file.BudgetControllerURL != "" {
		proxy, err = cluster.NewBudgetProxyClient(cluster.NodeProxyClientConfig{Cluster: file.Cluster, Node: file.Node, ControllerURL: file.BudgetControllerURL, Token: token, AllowHTTP: file.BudgetAllowHTTP, CAFile: file.BudgetCAFile})
		if err != nil {
			return out, err
		}
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return out, bad
	}
	boundary.CredentialNames = []string{file.DSNEnv, file.TokenEnv}
	authority := &postgres.Store{
		Pool: pool, Cluster: file.Cluster, Codec: codec, NodeTokenSHA: contract.SHA256([]byte(token)),
	}
	return host.NodeConfig{BudgetProxy: proxy, Authority: authority, ID: file.Node, Token: token, Capacity: file.Capacity, Boundary: boundary, AutoFetch: file.AutoFetch, ManagedRoot: file.ManagedRoot}, nil
}

func runNode(ctx context.Context, opts Options, argv []string) int {
	if len(argv) == 0 || argv[0] != "serve" {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	fs := flag.NewFlagSet("node serve", flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	config := fs.String("config", "", "")
	address := fs.String("host", "127.0.0.1", "")
	port := fs.String("port", "8799", "")
	uds := fs.String("uds", "", "")
	cert := fs.String("tls-cert", "", "")
	key := fs.String("tls-key", "", "")
	if fs.Parse(argv[1:]) != nil || *config == "" || fs.NArg() != 0 {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	if err := validateServeUnixFlags(fs); err != nil {
		return emit(opts, envelope.FromError(err))
	}
	cfg, err := loadNode(ctx, *config)
	if err != nil {
		return emit(opts, envelope.FromError(err))
	}
	authority := cfg.NodeAuthority()
	defer authority.Close()
	if cfg.BudgetProxy != nil {
		defer cfg.BudgetProxy.Close()
	}
	s, err := host.Bootstrap(ctx)
	if err != nil {
		return emit(opts, envelope.FromError(err))
	}
	defer s.Close()
	closeNode, err := s.BindNode(ctx, cfg)
	if err != nil {
		return emit(opts, envelope.FromError(err))
	}
	defer closeNode()
	observe, stopObserve := context.WithTimeout(ctx, 5*time.Second)
	if _, err := s.Layout.StartObserver(observe); err != nil && ctx.Err() == nil {
		_, _ = fmt.Fprintln(opts.Err, envelope.FromError(err).Error.Code)
	}
	stopObserve()
	heartbeatCtx, cancel := context.WithCancel(ctx)
	finished := make(chan struct{})
	defer func() { cancel(); <-finished }()
	go func() {
		defer close(finished)
		tick := time.NewTicker(15 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-heartbeatCtx.Done():
				return
			case <-tick.C:
				call, cancel := context.WithTimeout(heartbeatCtx, 5*time.Second)
				err := s.Node.RecordHeartbeat(call, authority)
				cancel()
				if err == nil {
					call, cancel = context.WithTimeout(heartbeatCtx, 5*time.Second)
					err = s.ReconcileNodeBudgets(call)
					cancel()
				}
				if err != nil && heartbeatCtx.Err() == nil {
					_, _ = fmt.Fprintln(opts.Err, envelope.FromError(err).Error.Code)
				}
			}
		}
	}()
	return serveRole(ctx, opts, netJoin(*address, *port), *uds, *cert, *key, executionNodeMux(s.NodeRPC))
}

func executionNodeMux(rpc http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.Handle(cluster.NodeRPCPath, rpc)
	return mux
}
