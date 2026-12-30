package http

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"html/template"
	"mime"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/validate"
)

const (
	browserCookie         = "ato_personal_session"
	browserLifetime       = 8 * time.Hour
	browserClockSkew      = 30 * time.Second
	browserSessionVersion = 1
	maxBrowserRevocations = 2048
)

type browserSession struct {
	Version   int               `json:"version"`
	Principal ports.PrincipalID `json:"principal"`
	BasePath  string            `json:"base_path"`
	IssuedAt  int64             `json:"issued_at"`
	IssuedNS  int32             `json:"issued_ns,omitempty"`
	ExpiresAt int64             `json:"expires_at"`
	Nonce     string            `json:"nonce"`
}

func (s browserSession) issuedUnixNano() int64 {
	return s.IssuedAt*int64(time.Second) + int64(s.IssuedNS)
}

type revokedSession struct {
	principal ports.PrincipalID
	issuedNS  int64
	expiresAt int64
}

type taskBrowser struct {
	service          *Service
	basePath         string
	revocationPath   string
	mu               sync.Mutex
	revoked          map[string]revokedSession
	cutoff           map[ports.PrincipalID]int64
	globalCutoffNS   int64
	lastModTimeNS    int64
	lastSize         int64
	corruptObserved  bool
	corruptModTimeNS int64
	corruptSize      int64
	limiter          *loginRateLimiter
}

func (b *taskBrowser) loginLimiter() *loginRateLimiter {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limiter == nil {
		var cfg LoginRateLimit
		if b.service != nil {
			cfg = b.service.LoginRateLimit
		}
		b.limiter = newLoginRateLimiter(cfg, nil)
	}
	return b.limiter
}

//go:embed task_browser.html
var browserHTML string

var taskPage = template.Must(template.New("task-page").Funcs(template.FuncMap{
	"taskPath": func(basePath string, id ports.TaskID) string {
		return basePath + presentation.TaskWebPath(id)
	},
	"taskRow": func(basePath string, row presentation.TaskSurfaceRow) any {
		return struct {
			BasePath string
			presentation.TaskSurfaceRow
		}{basePath, row}
	},
	"time": func(t *time.Time) string {
		if t == nil || t.IsZero() {
			return "未知"
		}
		return t.UTC().Format("2006-01-02 15:04:05 UTC")
	},
	"eventTime": func(at float64) string {
		return time.UnixMilli(int64(at * 1000)).UTC().Format("2006-01-02 15:04:05 UTC")
	},
	"action": func(row presentation.TaskSurfaceRow, name string) bool {
		return slices.ContainsFunc(row.Actions, func(a presentation.TaskSurfaceAction) bool { return a.Name == name })
	},
	"binding": browserBinding,
}).Parse(browserHTML))

type taskPageData struct {
	BasePath    string
	ID          ports.TaskID
	Question    ports.RequestID
	Run         ports.RunID
	PageCursor  string
	Principal   ports.PrincipalID
	View        *presentation.TaskSurface
	Timeline    *ports.TimelinePage
	Key         string
	Message     string
	Receipt     string
	CanAdd      bool
	CanStop     bool
	CanDownload bool
}

func (b *taskBrowser) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")

	id, ok := strings.CutPrefix(r.URL.Path, presentation.TaskWebPrefix)
	if !ok || !contract.ValidID(id, "task") || r.URL.RawPath != "" {
		http.NotFound(w, r)
		return
	}
	host := strings.ToLower(r.Host)
	cfg := b.service.currentConfig()
	r = r.WithContext(auth.WithConfig(r.Context(), cfg))
	if !cfg.AllowedHosts[host] {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	secureOrigin := cfg.AllowedOrigins["https://"+host]
	httpOrigin := loopbackHost(host) && cfg.AllowedOrigins["http://"+host]
	if !secureOrigin && !httpOrigin {
		http.NotFound(w, r)
		return
	}
	page := taskPageData{BasePath: b.basePath, ID: ports.TaskID(id)}
	current, session := b.principal(r, ports.OpTaskSurface)
	page.Principal = current.Name
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	ctx = auth.WithPrincipal(ctx, current)
	caller := auth.NetworkCaller(current, ports.OriginREST, current.Authority)
	args := map[string]any{"task_id": id, "details": true}
	switch r.Method {
	case http.MethodGet:
		query, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			http.Error(w, "Bad request", http.StatusBadRequest)
			return
		}
		if query.Has("run_id") {
			if len(query) != 1 && (len(query) != 2 || !query.Has("page_cursor")) || !page.setTimelineTarget(query) {
				http.Error(w, "Bad request", http.StatusBadRequest)
				return
			}
			if current.Name == "" {
				renderTaskPage(w, http.StatusUnauthorized, page)
				return
			}
			b.timeline(ctx, w, caller, page, page.Run, page.PageCursor)
			return
		}
		if len(query) > 1 {
			http.Error(w, "Bad request", http.StatusBadRequest)
			return
		}
		for key, values := range query {
			switch {
			case key == "cursor" && len(values) == 1:
				args["cursor"] = values[0]
			case key == "question" && len(values) == 1 && contract.ValidID(values[0], "request"):
				page.Question = ports.RequestID(values[0])
			default:
				http.Error(w, "Bad request", http.StatusBadRequest)
				return
			}
		}
		if current.Name == "" {
			renderTaskPage(w, http.StatusUnauthorized, page)
			return
		}
	case http.MethodPost:
		origin := r.Header.Values("Origin")
		if len(origin) != 1 || !(secureOrigin && origin[0] == "https://"+host || httpOrigin && origin[0] == "http://"+host) {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		if !prepareBrowserRequest(w, r, cfg.MaxBodyBytes, true) {
			return
		}
		if r.PostForm.Get("action") == "login" {
			if (r.PostForm.Has("run_id") || r.PostForm.Has("page_cursor")) &&
				(r.PostForm.Has("question_id") || !page.setTimelineTarget(r.PostForm)) {
				http.Error(w, "Bad request", http.StatusBadRequest)
				return
			}
			if id := r.PostForm.Get("question_id"); contract.ValidID(id, "request") {
				page.Question = ports.RequestID(id)
			}
			status := b.handleBrowserLogin(w, r, session, strings.HasPrefix(origin[0], "https://"), ports.OpTaskSurface)
			if status == http.StatusUnauthorized {
				page.Message = "个人凭据无效。"
				renderTaskPage(w, status, page)
			} else if status == http.StatusTooManyRequests {
				page.Message = "登录尝试过于频繁，请稍后重试。"
				renderTaskPage(w, status, page)
			}
			if status != http.StatusOK {
				return
			}
			target := presentation.TaskQuestionWebPath(page.ID, page.Question)
			if page.Run != "" {
				query := url.Values{"run_id": {string(page.Run)}}
				if page.PageCursor != "" {
					query.Set("page_cursor", page.PageCursor)
				}
				target = presentation.TaskWebPath(page.ID) + "?" + query.Encode()
			}
			http.Redirect(w, r, b.basePath+target, http.StatusSeeOther)
			return
		}
		if current.Name == "" {
			renderTaskPage(w, http.StatusUnauthorized, page)
			return
		}
		if r.PostForm.Get("action") == "logout" {
			if err := b.logout(w, session, strings.HasPrefix(origin[0], "https://")); err != nil {
				http.Error(w, "Service unavailable", http.StatusServiceUnavailable)
				return
			}
			http.Redirect(w, r, b.basePath+presentation.TaskWebPath(page.ID), http.StatusSeeOther)
			return
		}
		b.mutate(ctx, w, r, caller, page)
		return
	default:
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	result := b.service.Gateway.Call(ctx, caller, ports.OpTaskSurface, args)
	if !result.OK {
		page.Message = result.Error.Message
		renderTaskPage(w, envelope.HTTPStatus(result), page)
		return
	}
	var view presentation.TaskSurface
	if json.Unmarshal(result.Data, &view) != nil {
		http.Error(w, "Invalid task response", http.StatusInternalServerError)
		return
	}
	key, err := contract.NewID("request")
	if err != nil {
		http.Error(w, "Service unavailable", http.StatusServiceUnavailable)
		return
	}
	page.View, page.Key = &view, key
	page.CanStop = !view.Task.Stopped && view.Task.Status != "completed" && current.HasScope(ports.OpStop)
	page.CanDownload = current.Authority == ports.LocalAuthority && view.Task.Kind == ports.StandaloneTask && view.Task.Repo == "" &&
		b.service.Ops[ports.OpArtifact].Operation != "" && current.HasScope(ports.OpArtifact)
	page.CanAdd = !view.Task.Stopped && current.HasScope(ports.OpInputAdd) && slices.Contains(
		[]string{"queued", "pending", "waiting_input", "blocked", "running"}, view.Task.Status)
	renderTaskPage(w, http.StatusOK, page)
}

func (page *taskPageData) setTimelineTarget(values url.Values) bool {
	run, cursor := values.Get("run_id"), values.Get("page_cursor")
	if len(values["run_id"]) != 1 || !contract.ValidID(run, "run") ||
		values.Has("page_cursor") && (len(values["page_cursor"]) != 1 || cursor == "" || len(cursor) > ports.TimelineCursorMax) {
		return false
	}
	page.Run, page.PageCursor = ports.RunID(run), cursor
	return true
}

func (b *taskBrowser) timeline(ctx context.Context, w http.ResponseWriter, caller ports.Caller, page taskPageData, run ports.RunID, cursor string) {
	args := map[string]any{"task_id": string(page.ID), "run_id": string(run)}
	if cursor != "" {
		args["page_cursor"] = cursor
	}
	result := b.service.Gateway.Call(ctx, caller, ports.OpTrace, args)
	if !result.OK {
		page.Message = result.Error.Message
		renderTaskPage(w, envelope.HTTPStatus(result), page)
		return
	}
	var timeline ports.TimelinePage
	if json.Unmarshal(result.Data, &timeline) != nil || timeline.Version != ports.TimelineVersion ||
		timeline.TaskID != page.ID || timeline.RunID == nil || *timeline.RunID != run {
		http.Error(w, "Invalid timeline response", http.StatusBadGateway)
		return
	}
	page.Timeline = &timeline
	renderTaskPage(w, http.StatusOK, page)
}

func browserBinding(row presentation.TaskSurfaceRow) string {
	raw, _ := json.Marshal(ports.ResumeBinding{Run: row.Run, Generation: row.Generation, Epoch: row.Epoch})
	return string(raw)
}

func (b *taskBrowser) mutate(ctx context.Context, w http.ResponseWriter, r *http.Request, caller ports.Caller, page taskPageData) {
	args := map[string]any{"task_id": string(page.ID), "request_id": r.PostForm.Get("request_id")}
	var op ports.Operation
	switch r.PostForm.Get("action") {
	case "answer":
		op = ports.OpAnswer
		args["question_id"], args["answer"] = r.PostForm.Get("question_id"), r.PostForm.Get("answer")
		if occurrence := r.PostForm.Get("occurrence_id"); occurrence != "" {
			args["occurrence_id"] = occurrence
		}
	case "stop":
		op = ports.OpStop
	case "resume":
		op = ports.OpResume
		binding, err := validate.StrictObject([]byte(r.PostForm.Get("binding")))
		if err != nil {
			http.Error(w, "Bad request", http.StatusBadRequest)
			return
		}
		args["expected_binding"] = binding
	case "accept":
		op = ports.OpAccept
		if note := r.PostForm.Get("evidence"); note != "" {
			args["evidence"] = note
		}
		if occurrence := r.PostForm.Get("occurrence_id"); occurrence != "" {
			args["occurrence_id"] = occurrence
		} else if product := r.PostForm.Get("product_id"); product != "" {
			args["product_id"], args["run_id"] = product, r.PostForm.Get("run_id")
			args["generation"], args["input_sha256"] = r.PostForm.Get("generation"), r.PostForm.Get("input_sha256")
		} else {
			http.Error(w, "Bad request", http.StatusBadRequest)
			return
		}
	case "input_add":
		op = ports.OpInputAdd
		if id := r.PostForm.Get("withdraw_input_id"); id != "" {
			args["withdraw_input_id"] = id
		} else {
			args["text"] = r.PostForm.Get("text")
			if replaces := r.PostForm.Get("supersedes_input_id"); replaces != "" {
				args["supersedes_input_id"] = replaces
			}
		}
	default:
		http.Error(w, "Bad request", http.StatusBadRequest)
		return
	}
	result := b.service.Gateway.Call(ctx, caller, op, args)
	if !result.OK {
		page.Message = result.Error.Message
		renderTaskPage(w, envelope.HTTPStatus(result), page)
		return
	}
	if op == ports.OpInputAdd {
		var in ports.InputRecord
		if json.Unmarshal(result.Data, &in) == nil {
			page.Message = "材料已存储，修订 " + strconv.FormatInt(int64(in.Revision), 10) + "。"
		}
	} else {
		var receipt ports.ControlReceipt
		if json.Unmarshal(result.Data, &receipt) == nil && receipt.State == ports.EffectApplied {
			page.Message = "操作已记录。"
		} else {
			page.Message = "请求已受理。请刷新任务查看执行结果。"
		}
		if receipt.Command != nil {
			page.Receipt = string(*receipt.Command)
		}
	}
	if page.Receipt == "" {
		page.Receipt = r.PostForm.Get("request_id")
	}
	renderTaskPage(w, http.StatusOK, page)
}

func renderTaskPage(w http.ResponseWriter, status int, page taskPageData) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_ = taskPage.Execute(w, page)
}

func loopbackHost(host string) bool {
	value, _, err := net.SplitHostPort(host)
	if err != nil {
		value = strings.Trim(host, "[]")
	}
	return value == "localhost" || net.ParseIP(value).IsLoopback()
}

func isFormURLEncoded(r *http.Request) bool {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return err == nil && media == "application/x-www-form-urlencoded"
}

func (b *taskBrowser) sessionCookie(secure bool) *http.Cookie {
	c := &http.Cookie{Name: browserCookie, Path: "/", HttpOnly: true, Secure: secure, SameSite: http.SameSiteLaxMode}
	if b.basePath != "" {
		c.Name += "_" + strings.TrimPrefix(b.basePath, "/")
		c.Path = b.basePath
	}
	return c
}

func browserSessionMAC(payload, token string) []byte {
	key := sha256.Sum256([]byte("ato-browser-session-v1:" + token))
	mac := hmac.New(sha256.New, key[:])
	_, _ = mac.Write([]byte(payload))
	return mac.Sum(nil)
}

func (b *taskBrowser) principal(r *http.Request, required ports.Operation) (auth.Principal, browserSession) {
	cookie, err := r.Cookie(b.sessionCookie(false).Name)
	if err != nil || len(cookie.Value) > 4096 {
		return auth.Principal{}, browserSession{}
	}
	payload, signature, ok := strings.Cut(cookie.Value, ".")
	if !ok {
		return auth.Principal{}, browserSession{}
	}
	encoded := base64.RawURLEncoding
	raw, err := encoded.DecodeString(payload)
	var session browserSession
	if err != nil || json.Unmarshal(raw, &session) != nil {
		return auth.Principal{}, browserSession{}
	}
	p := b.service.requestConfig(r.Context()).Principals[session.Principal]
	now := time.Now().Unix()
	if !p.Personal || p.Token == "" || p.Name != session.Principal ||
		session.Version != browserSessionVersion || session.BasePath != b.basePath || session.Nonce == "" ||
		session.IssuedNS < 0 || session.IssuedNS >= int32(time.Second) ||
		session.IssuedAt > now+int64(browserClockSkew/time.Second) || session.ExpiresAt <= now ||
		session.ExpiresAt != session.IssuedAt+int64(browserLifetime/time.Second) {
		return auth.Principal{}, browserSession{}
	}
	provided, err := encoded.Strict().DecodeString(signature)
	if err != nil || !hmac.Equal(provided, browserSessionMAC(payload, p.Token)) {
		return auth.Principal{}, browserSession{}
	}
	issuedNS := session.issuedUnixNano()
	b.mu.Lock()
	b.syncFromDiskLocked(time.Unix(now, 0))
	revoked := b.revoked[session.Nonce].expiresAt > now ||
		(b.globalCutoffNS > 0 && issuedNS <= b.globalCutoffNS) ||
		(b.cutoff != nil && b.cutoff[session.Principal] > 0 && issuedNS <= b.cutoff[session.Principal])
	b.mu.Unlock()
	if revoked {
		return auth.Principal{}, browserSession{}
	}
	if required != "" && !p.HasScope(required) || !b.activeSession(r.Context(), p) {
		return auth.Principal{}, session
	}
	return p, session
}

func (b *taskBrowser) revoke(session browserSession) error {
	now := time.Now()
	nowSec := now.Unix()
	if session.ExpiresAt <= nowSec || session.Nonce == "" || session.Principal == "" {
		return nil
	}
	issuedNS := session.issuedUnixNano()
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.revoked == nil {
		b.revoked = make(map[string]revokedSession)
	}
	if b.cutoff == nil {
		b.cutoff = make(map[ports.PrincipalID]int64)
	}
	pruneBrowserRevocations(b.revoked, b.cutoff, &b.globalCutoffNS, nowSec)
	alreadyCovered := (b.globalCutoffNS > 0 && issuedNS <= b.globalCutoffNS) ||
		(b.cutoff[session.Principal] > 0 && issuedNS <= b.cutoff[session.Principal])
	if !alreadyCovered {
		if _, listed := b.revoked[session.Nonce]; !listed && len(b.revoked) >= maxBrowserRevocations {
			compactBrowserRevocations(b.revoked, b.cutoff)
			alreadyCovered = b.cutoff[session.Principal] > 0 && issuedNS <= b.cutoff[session.Principal]
		}
		if !alreadyCovered {
			b.revoked[session.Nonce] = revokedSession{
				principal: session.Principal,
				issuedNS:  issuedNS,
				expiresAt: session.ExpiresAt,
			}
		}
	}
	if b.revocationPath == "" {
		return nil
	}
	snap, err := mergeAndSaveBrowserRevocations(b.revocationPath, b.revoked, b.cutoff, b.globalCutoffNS,
		b.corruptObserved, b.corruptModTimeNS, b.corruptSize, now)
	if err != nil {
		return err
	}
	b.revoked = snap.revoked
	b.cutoff = snap.cutoff
	b.globalCutoffNS = snap.globalCutoffNS
	b.lastModTimeNS = snap.modTimeNS
	b.lastSize = snap.size
	b.corruptObserved = false
	b.corruptModTimeNS = 0
	b.corruptSize = 0
	return nil
}

func (b *taskBrowser) logout(w http.ResponseWriter, session browserSession, secure bool) error {
	err := b.revoke(session)
	cookie := b.sessionCookie(secure)
	cookie.MaxAge = -1
	http.SetCookie(w, cookie)
	return err
}

func prepareBrowserRequest(w http.ResponseWriter, r *http.Request, limit int64, noQuery bool) bool {
	if !isFormURLEncoded(r) || noQuery && r.URL.RawQuery != "" {
		http.Error(w, "Bad request", http.StatusBadRequest)
		return false
	}
	if limit <= 0 || limit > 32<<10 {
		limit = 32 << 10
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Bad request", http.StatusBadRequest)
		return false
	}
	return true
}

func (b *taskBrowser) handleBrowserLogin(w http.ResponseWriter, r *http.Request, session browserSession, secure bool, operation ports.Operation) int {
	limiter := b.loginLimiter()
	clientKey := b.loginClientKey(r)
	if retryAfter, ok := limiter.allow(clientKey); !ok {
		writeRetryAfter(w, retryAfter)
		return http.StatusTooManyRequests
	}
	p, err := b.authenticate(r.Context(), r.PostForm.Get("credential"))
	if err != nil || !p.HasScope(operation) {
		limiter.recordFailure(clientKey)
		return http.StatusUnauthorized
	}
	if err := b.revoke(session); err != nil {
		http.Error(w, "Service unavailable", http.StatusServiceUnavailable)
		return http.StatusServiceUnavailable
	}
	if !b.login(w, p, secure) {
		http.Error(w, "Service unavailable", http.StatusServiceUnavailable)
		return http.StatusServiceUnavailable
	}
	limiter.reset(clientKey)
	return http.StatusOK
}

func (b *taskBrowser) login(w http.ResponseWriter, p auth.Principal, secure bool) bool {
	var nonce [32]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return false
	}
	encoded := base64.RawURLEncoding
	now := time.Now()
	ts := now.UnixNano()
	b.mu.Lock()
	b.syncFromDiskLocked(now)
	if b.cutoff != nil && ts <= b.cutoff[p.Name] {
		ts = b.cutoff[p.Name] + 1
	}
	if b.globalCutoffNS > 0 && ts <= b.globalCutoffNS {
		ts = b.globalCutoffNS + 1
	}
	b.mu.Unlock()
	issuedAt := ts / int64(time.Second)
	issuedNS := int32(ts % int64(time.Second))
	if issuedAt > now.Unix()+int64(browserClockSkew/time.Second) {
		return false
	}
	expiresAt := issuedAt + int64(browserLifetime/time.Second)
	session := browserSession{
		Version: browserSessionVersion, Principal: p.Name, BasePath: b.basePath,
		IssuedAt: issuedAt, IssuedNS: issuedNS, ExpiresAt: expiresAt,
		Nonce: encoded.EncodeToString(nonce[:]),
	}
	raw, err := json.Marshal(session)
	if err != nil {
		return false
	}
	payload := encoded.EncodeToString(raw)
	cookie := b.sessionCookie(secure)
	cookie.Value = payload + "." + encoded.EncodeToString(browserSessionMAC(payload, p.Token))
	cookie.Expires = time.Unix(expiresAt, 0)
	http.SetCookie(w, cookie)
	return true
}
