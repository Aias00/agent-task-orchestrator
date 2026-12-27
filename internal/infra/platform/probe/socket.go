package platformprobe

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"time"
)

func CheckSocket(ctx context.Context, kind string) error {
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
