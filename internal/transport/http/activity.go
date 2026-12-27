package http

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

type activitySessionKey struct{}

func (s *Service) streamActivity(w http.ResponseWriter, r *http.Request, caller ports.Caller, args map[string]any, board bool, res envelope.Result) {
	ctrl := http.NewResponseController(w)
	cfg := s.requestConfig(r.Context())
	validSession, _ := r.Context().Value(activitySessionKey{}).(func() bool)
	authorized := func() bool {
		return s.currentConfig().Generation() == cfg.Generation() && (validSession == nil || validSession())
	}
	call := s.Gateway.Call
	if board {
		call = s.Gateway.CallBoard
	}
	started := false
	for authorized() {
		if started {
			ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
			res = call(ctx, caller, ports.OpActivity, args)
			cancel()
			if !authorized() {
				return
			}
		}
		if !res.OK {
			return
		}
		var page ports.ActivityPage
		if json.Unmarshal(res.Data, &page) != nil {
			return
		}
		if !started {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Accel-Buffering", "no")
			started = true
		}
		_ = ctrl.SetWriteDeadline(time.Now().Add(15 * time.Second))
		if page.NextCursor != "" {
			if _, err := fmt.Fprintf(w, "id: %s\n", page.NextCursor); err != nil {
				return
			}
			args["after_cursor"] = page.NextCursor
		}
		if _, err := fmt.Fprintf(w, "event: activity\ndata: %s\n\n", res.Data); err != nil {
			return
		}
		if ctrl.Flush() != nil {
			return
		}
		if page.HasMore {
			continue
		}
		if page.Summary.Terminal() {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(time.Second):
		}
	}
}
