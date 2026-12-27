package envelope

import (
	"encoding/json"
	"net/http"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

const IngressHeader = "X-ATO-Ingress-ID"

// WriteHTTP writes a JSON envelope with the status and cache policy for the response.
func WriteHTTP(w http.ResponseWriter, res Result, status int) {
	if status == 0 {
		status = HTTPStatus(res)
	}
	headers := w.Header()
	if res.IngressID != "" {
		headers.Set(IngressHeader, res.IngressID)
	}
	if res.Error != nil && res.Error.Code == ports.ErrAuthRequired {
		headers.Set("WWW-Authenticate", "Bearer")
	}
	if headers.Get("Cache-Control") == "" {
		headers.Set("Cache-Control", "no-store")
	}
	headers.Set("Content-Type", "application/json")
	headers.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(res)
}
