package provider

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// CodexQueueEmpty inspects at most one queued submission. No thread resume,
// turn or queue mutation is required. The returned input is never logged.
func (a Adapter) CodexQueueEmpty(ctx context.Context, req ports.ExecRequest, target string) (empty bool, err error) {
	child, err := a.Exec.Start(ctx, req, ports.ExecHooks{})
	if err != nil {
		return false, err
	}
	wire := openStdio(ctx, child, 8<<20)
	defer func() {
		if cleanup := wire.finish(ctx, a.Inspector); cleanup != nil {
			empty, err = false, cleanup
		}
	}()
	s := appServer{wire: wire, ticker: time.NewTicker(time.Second)}
	defer s.ticker.Stop()
	_, err = s.rpc(ctx, "initialize", map[string]any{
		"clientInfo":   map[string]string{"name": "ato", "version": "1"},
		"capabilities": map[string]bool{"experimentalApi": true},
	}, false)
	if err != nil {
		return false, err
	}
	if err := wire.write(ctx, map[string]string{"method": "initialized"}); err != nil {
		return false, err
	}
	result, err := s.rpc(ctx, "thread/queue/list", map[string]any{"threadId": target, "limit": 1}, false)
	if err != nil {
		// Only JSON-RPC method-not-found is evidence of missing support.
		// Timeouts, protocol failures and other rejections remain unknown.
		var failure rpcError
		if errors.As(err, &failure) && failure.code == -32601 {
			return false, contract.Error(ports.ErrUnsupportedCapability, nil)
		}
		return false, err
	}
	items := field[[]json.RawMessage](result, "data")
	if items == nil {
		return false, errors.New("Codex queue list unavailable")
	}
	return len(items) == 0, nil
}
