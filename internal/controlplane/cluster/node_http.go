package cluster

import (
	"errors"
	"io"
	"mime"
	"net/http"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func setNodeHTTPHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
}

func nodeHTTPRoute(r *http.Request, path string) ports.ErrorCode {
	if r.URL.Path != path || r.URL.RawQuery != "" || r.URL.ForceQuery {
		return ports.ErrNotFound
	}
	if r.Method != http.MethodPost {
		return ports.ErrMethodNotAllowed
	}
	return ""
}

func readNodeHTTPBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, error) {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if len(r.Header.Values("Content-Type")) != 1 || err != nil || media != "application/json" {
		return nil, contract.Error(ports.ErrUsage, nil)
	}
	if limit <= 0 || limit > maxRPCBytes {
		limit = maxRPCBytes
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err == nil {
		return data, nil
	}
	var size *http.MaxBytesError
	if errors.As(err, &size) {
		return nil, contract.Error(ports.ErrBodyTooLarge, nil)
	}
	return nil, contract.Error(ports.ErrInvalidJSON, nil)
}
