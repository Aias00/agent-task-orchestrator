package cli

import "net/http"

func nodeHandler(opts Options) http.Handler {
	if opts.Host == nil || opts.Host.Node == nil {
		return nil
	}
	h := opts.Host.NodeRPC
	return http.HandlerFunc(h.ServeHTTP)
}
