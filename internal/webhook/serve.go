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
<<<<<<< 2e2f96535e8e5ff64d89cb67b45626a3fa203cab
		if j.message.direct && !cfg.allows(j.message, j.repo) {
			return outcome{state: rejected, code: "route_changed"}
		}
		return submitter.submit(ctx, j)
=======
		return cfg.submitOnRoute(ctx, submitter, j)
>>>>>>> 0363ceb489871a48bc2d8baad69310e283350553
	}, time.Now}
	var messaging *conversationWorker
	replies := map[string]func(context.Context, replyIntent) (string, string){}
	if cfg.feishuSecret != "" {
		feishu := &feishuReplies{app: cfg.feishu.app, secret: cfg.feishuSecret,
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
	return runErr
}
