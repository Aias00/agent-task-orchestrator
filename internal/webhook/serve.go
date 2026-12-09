package webhook

import (
	"context"
	"errors"
	"net"
	"net/http"
	"time"
)

// Serve runs the separate webhook listener and durable worker.
func Serve(ctx context.Context, configPath string) error {
	return ServeWithOptions(ctx, configPath, ServeOptions{})
}

// ServeOptions supplies optional conversation behavior and outbound transport.
type ServeOptions struct {
	Chat      ChatFactory
	Transport http.RoundTripper
}

func ServeWithOptions(ctx context.Context, configPath string, options ServeOptions) error {
	receiver, err := OpenReceiver(ctx, configPath, options)
	if err != nil {
		return err
	}
	defer receiver.Close()
	cfg := receiver.cfg
	listener, err := net.Listen("tcp", cfg.listen)
	if err != nil {
		return errors.New("cannot listen on configured loopback address")
	}
	srv := &http.Server{
		Handler:           receiver,
		ReadHeaderTimeout: 600 * time.Millisecond,
		ReadTimeout:       2 * time.Second,
		WriteTimeout:      2100 * time.Millisecond,
		IdleTimeout:       10 * time.Second,
		MaxHeaderBytes:    8 << 10,
	}
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	workerDone := make(chan error, 1)
	go func() { workerDone <- receiver.run(run) }()
	var noticeDone chan error
	if cfg.notificationOutbox {
		outbox := feishuNoticeWorker{store: receiver.worker.store, cfg: cfg, ato: receiver.ingress.ato, client: receiver.feishu}
		noticeDone = make(chan error, 1)
		go func() { noticeDone <- outbox.run(run) }()
	}
	var chatDone chan error
	if cfg.chat != nil && cfg.chat.ModelEnabled() {
		chatDone = make(chan error, 1)
		go func() { chatDone <- cfg.chat.Run(run, receiver.ChatHost()) }()
	}
	httpDone := make(chan error, 1)
	go func() { httpDone <- srv.Serve(listener) }()

	var runErr error
	workerStopped := false
	select {
	case <-ctx.Done():
	case err := <-workerDone:
		workerStopped = true
		if err != nil {
			runErr = errors.New("webhook worker could not access durable state")
		}
	case err := <-chatDone:
		chatDone = nil
		if err != nil {
			runErr = errors.New("webhook conversation worker could not access durable state")
		}
	case err := <-noticeDone:
		noticeDone = nil
		if err != nil {
			runErr = errors.New("webhook notification worker could not access durable state")
		}
	case err := <-httpDone:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			runErr = errors.New("webhook listener failed")
		}
	}
	cancel()
	shutdown, cancelShutdown := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelShutdown()
	if srv.Shutdown(shutdown) != nil {
		_ = srv.Close()
	}
	if !workerStopped {
		if err := <-workerDone; err != nil && runErr == nil {
			runErr = errors.New("webhook worker could not access durable state")
		}
	}
	if chatDone != nil {
		if err := <-chatDone; err != nil && runErr == nil {
			runErr = errors.New("webhook conversation worker could not access durable state")
		}
	}
	if noticeDone != nil {
		if err := <-noticeDone; err != nil && runErr == nil {
			runErr = errors.New("webhook notification worker could not access durable state")
		}
	}
	return runErr
}
