package cli

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

func netJoin(host, port string) string {
	return net.JoinHostPort(host, port)
}

func serveRole(ctx context.Context, opts Options, addr, uds, cert, key string, handler http.Handler) int {
	if (cert == "") != (key == "") || uds != "" && cert != "" {
		return emit(opts, envelope.Fail(ports.ErrInvalidServerConfig, "", nil))
	}
	srv := &http.Server{Addr: addr, Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	network, target := "tcp", addr
	if uds != "" {
		network, target = "unix", uds
	}
	ln, err := net.Listen(network, target)
	if err != nil {
		return emit(opts, envelope.Fail(ports.ErrBusy, "", nil))
	}
	defer ln.Close()
	if uds != "" {
		if err := os.Chmod(uds, 0600); err != nil {
			return emit(opts, envelope.FromError(err))
		}
	}
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if srv.Shutdown(shutdown) != nil {
				_ = srv.Close()
			}
		case <-done:
		}
	}()
	if cert != "" {
		err = srv.ServeTLS(ln, cert, key)
	} else {
		err = srv.Serve(ln)
	}
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return emit(opts, envelope.FromError(err))
	}
	return 0
}
