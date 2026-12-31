package webhook

import (
	"context"
	"net/http"
	"time"
)

// Receiver owns a webhook journal and its ingress and delivery workers.
type Receiver struct {
	cfg             settings
	ingress         *ingress
	worker          worker
	controls        *controlWorker
	feishu          *feishuReplies
	github          *githubReceiver
	providerClients []*http.Client
}

// OpenReceiver assembles a receiver without opening a listener or starting workers.
func OpenReceiver(ctx context.Context, configPath string, options ServeOptions) (*Receiver, error) {
	cfg, err := loadSettings(configPath)
	if err != nil {
		return nil, err
	}
	startup, cancelStartup := context.WithTimeout(ctx, 3*time.Second)
	db, err := openStore(startup, cfg.stateDir, cfg.endpoint, cfg.token)
	cancelStartup()
	if err != nil {
		return nil, err
	}
	db.notificationOutbox = cfg.notificationOutbox
	h := newIngress(db, cfg)
	ato := h.ato
	if options.Transport != nil {
		ato.client.Transport = options.Transport
	}
	r := &Receiver{cfg: cfg, ingress: h}
	r.worker = worker{db, func(ctx context.Context, j job) outcome {
		if j.natural && !cfg.chatPlacementAllowed(j.message, j.chatScope, j.repo, j.project, j.node) {
			return outcome{state: rejected, code: "route_changed"}
		}
		if (j.message.direct || j.chatScope != "") && !cfg.allows(j.message, j.repo) {
			return outcome{state: rejected, code: "route_changed"}
		}
		return cfg.submitOnRoute(ctx, ato, j)
	}, time.Now}
	client := func() *http.Client {
		c := directClient(6*time.Second, 4*time.Second)
		if options.Transport != nil {
			c.Transport = options.Transport
		}
		r.providerClients = append(r.providerClients, c)
		return c
	}
	replies := map[string]func(context.Context, replyIntent) (string, string){}
	if cfg.feishuSecret != "" {
		r.feishu = &feishuReplies{app: cfg.feishu.app, secret: cfg.feishuSecret, client: client()}
		replies["feishu"] = r.feishu.send
	}
	if cfg.telegram != nil {
		telegram := telegramReplies{bot: cfg.telegram.bot, token: cfg.telegram.token, client: client()}
		replies["telegram"] = telegram.send
	}
	if len(replies) > 0 {
		r.controls = &controlWorker{store: db, cfg: cfg, ato: ato, now: time.Now,
			send: func(ctx context.Context, reply replyIntent) (string, string) {
				if send := replies[reply.provider]; send != nil {
					return send(ctx, reply)
				}
				return "", "skipped"
			}}
	}
	if cfg.github != nil {
		r.github, err = openGitHubReceiver(db, cfg.github, ato, cfg.token, cfg.taskWebURL, time.Now)
		if err != nil {
			_ = db.close()
			return nil, err
		}
		if options.Transport != nil {
			r.github.writer.client.Transport = options.Transport
		}
		r.providerClients = append(r.providerClients, r.github.writer.client)
	}
	return r, nil
}

func (r *Receiver) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if r.github != nil && (req.URL.Path == githubPath || req.URL.Path == githubAssociations) {
		r.github.ServeHTTP(w, req)
		return
	}
	r.ingress.ServeHTTP(w, req)
}

// Step processes available core work. Call it from one worker at a time.
func (r *Receiver) Step(ctx context.Context) (bool, error) {
	settled := false
	if r.cfg.chat == nil {
		var err error
		settled, err = r.worker.store.settleDisabledChat(ctx, time.Now())
		if err != nil {
			return false, err
		}
	}
	worked, err := r.worker.stepWithControls(ctx, r.controls)
	return settled || worked, err
}

func (r *Receiver) chatHost() chatHost {
	return chatHost{store: r.worker.store, cfg: r.cfg, ato: r.ingress.ato}
}

// Close releases the journal. Call it after ingress and workers stop.
func (r *Receiver) Close() error {
	r.ingress.ato.client.CloseIdleConnections()
	for _, c := range r.providerClients {
		c.CloseIdleConnections()
	}
	return r.worker.store.close()
}
