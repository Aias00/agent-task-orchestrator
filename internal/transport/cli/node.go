package cli

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/postgres"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	nodev1 "github.com/Aias00/agent-task-orchestrator/internal/transport/node"
	"github.com/jackc/pgx/v5/pgxpool"
)

type nodeFile struct {
	listenerPolicy
	Cluster      ports.ClusterID            `json:"cluster_id"`
	Node         ports.NodeID               `json:"node_id"`
	DSNEnv       string                     `json:"dsn_env"`
	TokenEnv     string                     `json:"token_env"`
	Capacity     int                        `json:"capacity"`
	Repositories map[ports.RepoAlias]string `json:"repositories"`
}

func loadNode(ctx context.Context, path string) (host.NodeConfig, error) {
	var out host.NodeConfig
	var file nodeFile
	if err := readConfig(path, &file); err != nil {
		return out, err
	}
	bad := contract.Error(ports.ErrInvalidServerConfig, nil)
	dsn := os.Getenv(file.DSNEnv)
	token := configuredSecret(file.TokenEnv, clusterSecretName)
	if !filepath.IsAbs(os.Getenv("ATO_HOME")) || !filepath.IsAbs(os.Getenv("CODEX_HOME")) ||
		!contract.ValidAlias(string(file.Cluster)) || !contract.ValidAlias(string(file.Node)) ||
		!clusterSecretName.MatchString(file.DSNEnv) || dsn == "" || token == "" ||
		file.Capacity < 1 || file.Capacity > 1024 || len(file.Repositories) == 0 {
		return out, bad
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
	boundary.CredentialNames = []string{file.DSNEnv, file.TokenEnv}
	boundary.Principals = map[ports.PrincipalID]auth.Principal{"controller": {Name: "controller", Token: token, Authority: ports.ClusterAuthority}}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return out, bad
	}
	return host.NodeConfig{Authority: &postgres.Store{Pool: pool, Cluster: file.Cluster, Codec: codec, NodeTokenSHA: contract.SHA256([]byte(token))}, ID: file.Node, Token: token, Capacity: file.Capacity, Boundary: boundary}, nil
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
	legacy := fs.Bool("node-v1", false, "")
	if fs.Parse(argv[1:]) != nil || *config == "" || fs.NArg() != 0 {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	cfg, err := loadNode(ctx, *config)
	if err != nil {
		return emit(opts, envelope.FromError(err))
	}
	defer cfg.Authority.Pool.Close()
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
				err := s.Node.RecordHeartbeat(call, cfg.Authority)
				cancel()
				if err != nil && heartbeatCtx.Err() == nil {
					_, _ = fmt.Fprintln(opts.Err, envelope.FromError(err).Error.Code)
				}
			}
		}
	}()
	mux := http.NewServeMux()
	mux.Handle(cluster.NodeRPCPath, s.NodeRPC)
	if *legacy {
		b := s.Node.Binding
		v1 := &nodev1.Handler{Identity: nodev1.Identity{ClusterID: b.Cluster, NodeID: b.Node}, Node: s.Node, Binding: b, LookupCommand: cfg.Authority.BoundNodeCommand,
			LegacyDSH: host.LegacyDSHProbe(s.Layout),
			VerifyBinding: func(ctx context.Context, binding ports.NodeBinding) error {
				return cfg.Authority.VerifyLegacyNodeBinding(ctx, binding, cfg.Boundary.Repositories, cfg.Capacity)
			},
			ReconcileLegacy: s.Node.ReconcileLegacy, LegacyParent: s.Node.LegacyParent, MaxBodyBytes: cfg.Boundary.MaxBodyBytes}
		mux.Handle("/node/v1/rpc", &auth.Boundary{Config: cfg.Boundary, Handler: v1})
	}
	return serveRole(ctx, opts, netJoin(*address, *port), *uds, *cert, *key, mux)
}
