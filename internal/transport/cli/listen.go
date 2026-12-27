package cli

import (
	"context"
	"errors"
	"flag"
	"net"
	"net/http"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

func netJoin(host, port string) string {
	return net.JoinHostPort(host, port)
}

func newHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
}

func validateServeUnixFlags(fs *flag.FlagSet) error {
	var unixSocket, tcpOptions bool
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "uds":
			unixSocket = true
		case "host", "port", "tls-cert", "tls-key":
			tcpOptions = true
		}
	})
	if !unixSocket {
		return nil
	}
	if tcpOptions {
		return &ports.APIError{Code: ports.ErrUsage, Message: "--uds is mutually exclusive with TCP and TLS options."}
	}
	return platform.ValidateUnixSocketPath(fs.Lookup("uds").Value.String())
}

func serveRole(ctx context.Context, opts Options, addr, uds, cert, key string, handler http.Handler) int {
	if (cert == "") != (key == "") || uds != "" && cert != "" {
		return emit(opts, envelope.Fail(ports.ErrInvalidServerConfig, "", nil))
	}
	srv := newHTTPServer(addr, handler)
	var ln net.Listener
	var err error
	if uds != "" {
		ln, err = platform.ListenUnixService(ctx, uds)
		if err != nil {
			return emit(opts, envelope.FromError(err))
		}
	} else {
		ln, err = net.Listen("tcp", addr)
		if err != nil {
			return emit(opts, envelope.Fail(ports.ErrBusy, "", nil))
		}
	}
	defer ln.Close()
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
