package cli

import (
	"context"
	"flag"
	"net/http"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	api "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
)

// Only the OS operator can replace membership. The file contains references
// to node secrets. Neither the response nor the database stores bearer tokens.
func configureNodes(ctx context.Context, opts Options, args []string) int {
	fs := flag.NewFlagSet("nodes configure", flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	var file string
	controlSelector(fs, "file", "complete execution node inventory", &file)
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || file == "" || opts.Host == nil || opts.Host.Controller == nil {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	var cfg struct {
		Nodes map[ports.NodeID]struct {
			URL          string            `json:"url"`
			TokenEnv     string            `json:"token_env"`
			Capacity     int               `json:"capacity"`
			Repositories []ports.RepoAlias `json:"repositories"`
			Grants       []ports.RepoAlias `json:"grants"`
		} `json:"nodes"`
	}
	db := opts.Host.Controller
	digest := db.EmbeddedPolicyDigest()
	if err := readConfig(file, &cfg); err != nil || cfg.Nodes == nil {
		return emit(opts, envelope.Fail(ports.ErrInvalidServerConfig, "", nil))
	}
	peers := make(map[ports.NodeID]sqlite.EmbeddedPeer, len(cfg.Nodes))
	for id, n := range cfg.Nodes {
		token := configuredSecret(n.TokenEnv, clusterSecretName)
		if token == "" || n.Capacity < 1 || n.Capacity > 1024 || len(n.Repositories) == 0 {
			return emit(opts, envelope.Fail(ports.ErrInvalidServerConfig, "", nil))
		}
		peers[id] = sqlite.EmbeddedPeer{
			ClusterNodeConfig: record.ClusterNodeConfig{Capacity: n.Capacity, Repositories: n.Repositories, TokenSHA: contract.SHA256([]byte(token))},
			URL:               n.URL, TokenEnv: n.TokenEnv, Grants: n.Grants,
		}
	}
	err := opts.Host.ConfigureExecutionNodes(ctx, digest, peers)
	return emitValue(opts, map[string]any{"cluster_id": db.ClusterID(), "execution_nodes": len(peers)}, err)
}

func desktopNodeHandler(ctx context.Context, svc *host.Services, store *auth.ConfigStore, handler http.Handler, base string) (http.Handler, func(), error) {
	prefix, err := api.NormalizeBasePath(base)
	if err != nil {
		return nil, nil, err
	}
	proxy, err := svc.ExecutionProxy(func() (map[string]bool, int64) {
		active := store.Current()
		return active.AllowedHosts, active.MaxBodyBytes
	})
	if err != nil {
		return nil, nil, err
	}
	// Each transaction also checks the membership digest. Cancel outstanding
	// reverse fences even when a removed peer never calls back to finish one.
	db := svc.Controller.Session()
	lifetime, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer proxy.Close()
		check := time.NewTicker(time.Second)
		defer check.Stop()
		for {
			select {
			case <-lifetime.Done():
				return
			case <-check.C:
				if ports.Is(db.CheckSession(lifetime), ports.ErrBindingChanged) {
					return
				}
			}
		}
	}()
	closeProxy := func() { cancel(); <-done }
	return mountNodeAuthority(proxy, handler, prefix), closeProxy, nil
}
