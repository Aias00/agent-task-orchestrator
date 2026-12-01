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
	cfg, err := loadSettings(configPath)
	if err != nil {
		return err
	}
	startup, cancelStartup := context.WithTimeout(ctx, 3*time.Second)
	db, err := openStore(startup, cfg.stateDir, cfg.endpoint, cfg.token)
	cancelStartup()
	if err != nil {
		return err
	}
	defer db.close()
	listener, err := net.Listen("tcp", cfg.listen)
	if err != nil {
		return errors.New("cannot listen on configured loopback address")
	}
	srv := &http.Server{
		Handler:           newIngress(db, cfg),
		ReadHeaderTimeout: 600 * time.Millisecond,
		ReadTimeout:       2 * time.Second,
		WriteTimeout:      2100 * time.Millisecond,
		IdleTimeout:       10 * time.Second,
		MaxHeaderBytes:    8 << 10,
	}
	submitter := newSubmitter(cfg.endpoint, cfg.token)
	defer submitter.client.CloseIdleConnections()
	w := worker{db, func(ctx context.Context, j job) outcome {
		if j.natural && (cfg.chatScope(j.message) != j.chatScope || !cfg.allows(j.message, j.repo)) {
			return outcome{state: rejected, code: "route_changed"}
		}
		if (j.message.direct || j.chatScope != "") && !cfg.allows(j.message, j.repo) {
			return outcome{state: rejected, code: "route_changed"}
		}
		return submitter.submit(ctx, j)
	}, time.Now}
	var messaging *conversationWorker
	if cfg.feishuSecret != "" {
		replies := &feishuReplies{app: cfg.feishu.app, secret: cfg.feishuSecret,
			client: directClient(6*time.Second, 4*time.Second)}
		defer replies.client.CloseIdleConnections()
		messaging = &conversationWorker{store: db, cfg: cfg, ato: submitter, send: replies.send, now: time.Now}
	}
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	workerDone := make(chan error, 1)
	go func() { workerDone <- w.run(run, messaging) }()
	var chatDone chan error
	if cfg.chat != nil {
		model := newChatModel(cfg.chat)
		defer model.client.CloseIdleConnections()
		chat := chatWorker{store: db, cfg: cfg, ato: submitter, decide: model.decide, inspect: submitter.worktreeFacts, now: time.Now}
		chatDone = make(chan error, 1)
		go func() { chatDone <- chat.run(run) }()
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
	return runErr
}
