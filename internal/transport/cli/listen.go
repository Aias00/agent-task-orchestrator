package cli

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
)

func netJoin(host, port string) string {
	return net.JoinHostPort(host, port)
}

func serveTCP(ctx context.Context, addr string, handler http.Handler) int {
	srv := &http.Server{Addr: addr, Handler: handler}
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return 1
	}
	return 0
}

func serveUnix(ctx context.Context, path string, handler http.Handler) int {
	_ = os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "listen %s: %v\n", path, err)
		return 1
	}
	srv := &http.Server{Handler: handler}
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		return 1
	}
	return 0
}
