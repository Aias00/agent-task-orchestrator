package cli

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/sources"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/validate"
)

const sourcesEnv = "ATO_SOURCES_FILE"

type clusterSourceConfig struct {
	ID        string `json:"id"`
	Origin    string `json:"origin"`
	CAFile    string `json:"ca_file"`
	TokenEnv  string `json:"token_env"`
	TokenFile string `json:"token_file"`
}

type sourceConfig struct {
	Local    string                `json:"local"`
	Clusters []clusterSourceConfig `json:"clusters"`
}

// Only the operator's private registry can designate origins and credentials.
// Never interpret query fields, task documents or source IDs as endpoints.
func loadSources(path string) (sourceConfig, error) {
	var cfg sourceConfig
	bad := contract.Error(ports.ErrInvalidServerConfig, nil)
	file, err := openRegularNoFollow(path)
	if err != nil {
		return cfg, bad
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return cfg, bad
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != os.Geteuid() {
		return cfg, bad
	}
	raw, err := platform.ReadRegular(file, 65536)
	if err != nil {
		return cfg, bad
	}
	if _, err := validate.StrictObject(raw); err != nil {
		return cfg, bad
	}
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&cfg) != nil || cfg.Local != "" && !contract.ValidAlias(cfg.Local) || cfg.Local == "" && len(cfg.Clusters) == 0 {
		return cfg, bad
	}
	return cfg, validateSources(cfg)
}

func validateSources(cfg sourceConfig) error {
	bad := contract.Error(ports.ErrInvalidServerConfig, nil)
	ids := map[string]bool{cfg.Local: true}
	hosts := map[string]bool{}
	for _, c := range cfg.Clusters {
		u, err := url.Parse(c.Origin)
		if !contract.ValidAlias(c.ID) || ids[c.ID] || err != nil || u.Scheme != "https" || u.Hostname() == "" ||
			c.Origin != "https://"+u.Host || hosts[u.Host] || (c.TokenEnv == "") == (c.TokenFile == "") ||
			c.TokenEnv != "" && !serverSecretName.MatchString(c.TokenEnv) || c.TokenFile != "" && !filepath.IsAbs(c.TokenFile) ||
			c.CAFile != "" && !filepath.IsAbs(c.CAFile) {
			return bad
		}
		ids[c.ID], hosts[u.Host] = true, true
	}
	return nil
}

func unavailable(reason ports.ErrorCode) sources.Reader {
	return sources.ReadFunc(func(context.Context, ports.Operation, map[string]any) envelope.Result {
		return envelope.Fail(reason, "", nil)
	})
}

func clusterSource(c clusterSourceConfig) (sources.Reader, func()) {
	client, err := clusterClient(c)
	if err != nil {
		return unavailable(ports.ErrInvalidServerConfig), func() {}
	}
	reader := &sources.ClusterReader{ID: ports.ClusterID(c.ID), Origin: c.Origin, Client: client, Token: configuredPrincipalSecret(c.TokenEnv, c.TokenFile)}
	return reader, client.CloseIdleConnections
}

func clusterClient(c clusterSourceConfig) (*http.Client, error) {
	transport := &http.Transport{IdleConnTimeout: 90 * time.Second, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}}
	if c.CAFile != "" {
		cert, err := platform.ReadRegularFile(c.CAFile, 1<<20)
		pool := x509.NewCertPool()
		if err != nil || !pool.AppendCertsFromPEM(cert) {
			return nil, contract.Error(ports.ErrInvalidServerConfig, nil)
		}
		transport.TLSClientConfig.RootCAs = pool
	}

	return &http.Client{Transport: transport, Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return errors.New("redirect denied")
	}}, nil
}

func querySources(ctx context.Context, opts Options, path, selected string, op ports.Operation, args map[string]any, overview bool) int {
	return withSourceReaders(ctx, opts, path, selected, op, args, false, func(set sources.Set, query sources.Selection, local string) int {
		res := set.Query(ctx, query)
		if !overview || !res.OK {
			return emit(opts, res)
		}
		return emitOverview(opts, res, false, local)
	})
}

func withSourceReaders(ctx context.Context, opts Options, path, selected string, op ports.Operation, args map[string]any, controller bool, read func(sources.Set, sources.Selection, string) int) int {
	cfg, err := loadSources(path)
	if err != nil {
		return emit(opts, envelope.FromError(err))
	}
	query, err := sources.Select(op, args, selected)
	if err != nil {
		return emit(opts, envelope.FromError(err))
	}
	var set sources.Set
	if cfg.Local != "" && query.Includes(cfg.Local, ports.LocalAuthority) {
		gw := opts.Gateway
		if opts.Host != nil && gw.Backend.Queries == nil && opts.Host.Gateway != nil {
			gw = opts.Host.Gateway
		}
		q, _ := gw.Backend.Queries.(*host.LocalQueries)
		if opts.Host != nil {
			q = opts.Host.Queries
		}
		var initErr error
		if opts.Host == nil && gw.Backend.Queries == nil {
			var local *host.Services
			if controller {
				local, initErr = host.BootstrapControllerReads(ctx)
			} else if host.LayoutFromEnv().Embedded() {
				local, initErr = host.Bootstrap(ctx)
			} else {
				local, initErr = host.BootstrapSourceReadOnly(ctx)
			}
			if initErr == nil {
				defer local.Close()
				gw, q = local.Gateway, local.Queries
			}
		}
		// A worker's tasks.db is an execution replica, never a second owner.
		enrolled := controller && opts.Host != nil && opts.Host.Controller != nil
		if enrolled || gw.Backend.OpenTasks != nil || q == nil || q.App == nil || !q.App.NodeStore {
			var reader sources.Reader = sources.ReadFunc(func(ctx context.Context, op ports.Operation, params map[string]any) envelope.Result {
				return gw.Call(host.WithoutExecutionReplicas(gateway.WithSourceView(ctx)), auth.LocalCaller(), op, params)
			})
			if controller {
				caller := auth.LocalCaller()
				if enrolled {
					caller.Authority = ports.ClusterAuthority
				}
				read := controllerReader(*gw, caller)
				reader = sources.ReadFunc(func(ctx context.Context, op ports.Operation, params map[string]any) envelope.Result {
					return read.Read(host.WithoutExecutionReplicas(gateway.WithSourceView(ctx)), op, params)
				})
			}
			if initErr != nil {
				reason := envelope.FromError(initErr).Error.Code
				// Only an authorized read can confirm absence of a target.
				if reason == ports.ErrNotFound {
					reason = ports.ErrLocalSchemaMismatch
				}
				reader = unavailable(reason)
			}
			set = append(set, sources.Source{ID: cfg.Local, Authority: ports.LocalAuthority, Reader: reader})
		}
	}
	for _, c := range cfg.Clusters {
		if !query.Includes(c.ID, ports.ClusterAuthority) {
			continue
		}
		reader, closeIdle := clusterSource(c)
		defer closeIdle()
		set = append(set, sources.Source{ID: c.ID, Authority: ports.ClusterAuthority, Reader: reader})
	}
	return read(set, query, cfg.Local)
}
