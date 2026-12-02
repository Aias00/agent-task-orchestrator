package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/platformprobe"
)

func runWorkerProbe(ctx context.Context, opts Options, args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(opts.Err, "expected unix, loopback or darwin-pg-ipc")
		return 2
	}
	seen := map[string]bool{}
	code := 0
	for _, capability := range args {
		if seen[capability] {
			continue
		}
		seen[capability] = true
		var err error
		switch capability {
		case "darwin-pg-ipc":
			err = platformprobe.CheckIPCSandbox()
		case "unix", "loopback":
			err = probeSocket(ctx, capability)
		default:
			fmt.Fprintln(opts.Err, "unknown capability:", capability)
			return 2
		}
		result := map[string]any{"capability": capability, "ok": err == nil, "error": nil}
		if err != nil {
			result["error"] = err.Error()
			code = 1
		}
		if err := json.NewEncoder(opts.Out).Encode(result); err != nil {
			return 1
		}
	}
	return code
}
func probeSocket(ctx context.Context, kind string) error {
	network, address := "tcp4", "127.0.0.1:0"
	if kind == "unix" {
		dir, err := os.MkdirTemp("", "ato-s-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		network, address = "unix", filepath.Join(dir, "s")
	}
	listener, err := new(net.ListenConfig).Listen(ctx, network, address)
	if err != nil {
		return err
	}
	defer listener.Close()
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { listener.Close() })
	defer stop()
	client, err := new(net.Dialer).DialContext(ctx, network, listener.Addr().String())
	if err != nil {
		return err
	}
	defer client.Close()
	peer, err := listener.Accept()
	if err != nil {
		return err
	}
	defer peer.Close()
	deadline, _ := ctx.Deadline()
	client.SetDeadline(deadline)
	peer.SetDeadline(deadline)
	if _, err := io.WriteString(client, "x"); err != nil {
		return err
	}
	var b [1]byte
	if _, err := io.ReadFull(peer, b[:]); err != nil {
		return err
	}
	if b[0] != 'x' {
		return fmt.Errorf("local connection returned unexpected data")
	}
	return nil
}
