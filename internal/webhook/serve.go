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
	db.notificationOutbox = cfg.notificationOutbox
	listener, err := net.Listen("tcp", cfg.listen)
	if err != nil {
		return errors.New("cannot listen on configured loopback address")
	}
	ingress := newIngress(db, cfg)
	defer ingress.ato.client.CloseIdleConnections()
	srv := &http.Server{
		Handler:           ingress,
		ReadHeaderTimeout: 600 * time.Millisecond,
		ReadTimeout:       2 * time.Second,
		WriteTimeout:      2100 * time.Millisecond,
		IdleTimeout:       10 * time.Second,
		MaxHeaderBytes:    8 << 10,
	}
	submitter := newSubmitter(cfg.endpoint, cfg.token)
	defer submitter.client.CloseIdleConnections()
	w := worker{db, func(ctx context.Context, j job) outcome {
		if j.natural && (j.chatScope == "" || cfg.chatScope(j.message) != j.chatScope || !cfg.allows(j.message, j.repo)) {
			return outcome{state: rejected, code: "route_changed"}
		}
		if (j.message.direct || j.chatScope != "") && !cfg.allows(j.message, j.repo) {
			return outcome{state: rejected, code: "route_changed"}
		}
		return cfg.submitOnRoute(ctx, submitter, j)
	}, time.Now}
	var messaging *conversationWorker
	replies := map[string]func(context.Context, replyIntent) (string, string){}
	var feishu *feishuReplies
	if cfg.feishuSecret != "" {
		feishu = &feishuReplies{app: cfg.feishu.app, secret: cfg.feishuSecret,
			client: directClient(6*time.Second, 4*time.Second)}
		defer feishu.client.CloseIdleConnections()
		replies["feishu"] = feishu.send
	}
	if cfg.telegram != nil {
		telegram := telegramReplies{bot: cfg.telegram.bot, token: cfg.telegram.token,
			client: directClient(6*time.Second, 4*time.Second)}
		defer telegram.client.CloseIdleConnections()
		replies["telegram"] = telegram.send
	}
	if len(replies) > 0 {
		messaging = &conversationWorker{store: db, cfg: cfg, ato: submitter, now: time.Now,
			send: func(ctx context.Context, r replyIntent) (string, string) {
				if send := replies[r.provider]; send != nil {
					return send(ctx, r)
				}
				return "", "skipped"
			}}
	}
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	workerDone := make(chan error, 1)
	go func() { workerDone <- w.run(run, messaging) }()
	var noticeDone chan error
	if cfg.notificationOutbox {
		outbox := feishuNoticeWorker{store: db, cfg: cfg, ato: submitter, client: feishu}
		noticeDone = make(chan error, 1)
		go func() { noticeDone <- outbox.run(run) }()
	}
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
