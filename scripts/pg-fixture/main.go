// Owns a disposable socket-only PostgreSQL process until stdin closes.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	pg "github.com/Aias00/agent-task-orchestrator/internal/testfixture/postgres"
)

func run(ctx context.Context) (err error) {
	check := flag.Bool("check", false, "check fixture IPC admission")
	bin := flag.String("pg-bin", "", "absolute postgres binary directory")
	root := flag.String("root", "", "absolute private fixture directory")
	flag.Parse()
	if err := pg.CheckIPC(ctx); err != nil {
		return err
	}
	if *check {
		return nil
	}
	if !filepath.IsAbs(*root) || !filepath.IsAbs(*bin) {
		return errors.New("absolute root and pg-bin required")
	}
	data := filepath.Join(*root, "pg")
	observe, finish, err := pg.TrackData(ctx, data)
	if err != nil {
		return err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		defer cancel()
		if e := finish(cleanup); e != nil {
			_ = os.WriteFile(filepath.Join(*root, "preserve-fixture"), []byte(e.Error()), 0600)
			err = errors.Join(err, e)
		}
	}()
	// If the controller disappears during initdb, cancel the whole bootstrap group.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() { _, _ = io.Copy(io.Discard, os.Stdin); cancel() }()
	initCtx, stop := context.WithTimeout(ctx, time.Minute)
	defer stop()
	initdb := exec.CommandContext(initCtx, filepath.Join(*bin, "initdb"), "-D", data, "--username", "fixture", "--auth=trust", "--no-locale", "--encoding=UTF8")
	initdb.Dir = *root
	initdb.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	initdb.Cancel = func() error { return syscall.Kill(-initdb.Process.Pid, syscall.SIGKILL) }
	if out, e := initdb.CombinedOutput(); e != nil {
		return fmt.Errorf("initdb: %w: %s", e, out)
	}
	log, err := os.Create(filepath.Join(*root, "postgres.log"))
	if err != nil {
		return err
	}
	defer log.Close()
	server := exec.Command(filepath.Join(*bin, "postgres"), "-D", data, "-k", *root, "-p", "55432", "-c", "listen_addresses=")
	server.Stdout, server.Stderr, server.Dir = log, log, *root
	if err := server.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- server.Wait() }()
	exited := false
	defer func() {
		err = errors.Join(err, observe())
		if !exited {
			_ = server.Process.Signal(syscall.SIGINT)
			select {
			case e := <-done:
				err = errors.Join(err, e)
			case <-time.After(10 * time.Second):
				_ = server.Process.Signal(syscall.SIGQUIT)
				select {
				case <-done:
				case <-time.After(10 * time.Second):
					e := errors.New("private postgres did not stop")
					_ = os.WriteFile(filepath.Join(*root, "preserve-fixture"), []byte(e.Error()), 0600)
					err = errors.Join(err, e)
				}
			}
		}
	}()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case e := <-done:
			exited = true
			return fmt.Errorf("private postgres exited before readiness: %v", e)
		default:
		}
		probe := exec.CommandContext(ctx, filepath.Join(*bin, "pg_isready"), "-q", "-h", *root, "-p", "55432", "-U", "fixture", "-d", "postgres")
		if probe.Run() == nil {
			if err := observe(); err != nil {
				return err
			}
			fmt.Println("ready")
			select {
			case <-ctx.Done():
				return nil
			case e := <-done:
				exited = true
				return fmt.Errorf("private postgres exited: %v", e)
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	return errors.New("private PostgreSQL readiness timed out")
}
func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
