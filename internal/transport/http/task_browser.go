package http

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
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

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/validate"
)

const (
	browserCookie           = "ato_personal_session"
	browserLifetime         = 8 * time.Hour
	maxBrowserSessions      = 512
	maxSessionsPerPrincipal = 16
)

type browserSession struct {
	principal ports.PrincipalID
	token     ports.SHA256
	created   time.Time
	expires   time.Time
}

type taskBrowser struct {
	service  *Service
	mu       sync.Mutex
	sessions map[ports.SHA256]browserSession
}

//go:embed task_browser.html
var browserHTML string

var taskPage = template.Must(template.New("task-page").Funcs(template.FuncMap{
	"taskPath": presentation.TaskWebPath,
	"time": func(t *time.Time) string {
		if t == nil || t.IsZero() {
			return "未知"
		}
		return t.UTC().Format("2006-01-02 15:04:05 UTC")
	},
	"action": func(row presentation.TaskSurfaceRow, name string) bool {
		return slices.ContainsFunc(row.Actions, func(a presentation.TaskSurfaceAction) bool { return a.Name == name })
	},
	"binding": browserBinding,
}).Parse(browserHTML))

type taskPageData struct {
	ID        ports.TaskID
	Question  ports.RequestID
	Principal ports.PrincipalID
	View      *presentation.TaskSurface
	Key       string
	Message   string
	Receipt   string
	CanAdd    bool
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
	cfg := &b.service.Config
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
	page := taskPageData{ID: ports.TaskID(id)}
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
		if err != nil || len(query) > 1 {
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
		if r.URL.RawQuery != "" || !isFormURLEncoded(r) {
			http.Error(w, "Bad request", http.StatusBadRequest)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, min(cfg.MaxBodyBytes, 32<<10))
		if err := r.ParseForm(); err != nil {
			http.Error(w, "Bad request", http.StatusBadRequest)
			return
		}
		if r.PostForm.Get("action") == "login" {
			if id := r.PostForm.Get("question_id"); contract.ValidID(id, "request") {
				page.Question = ports.RequestID(id)
			}
			p, err := b.authenticate(r.Context(), r.PostForm.Get("credential"))
			if err != nil || !p.Personal || !p.HasScope(ports.OpTaskSurface) {
				page.Message = "个人凭据无效。"
				renderTaskPage(w, http.StatusUnauthorized, page)
				return
			}
			b.remove(session)
			if !b.login(w, p, strings.HasPrefix(origin[0], "https://")) {
				http.Error(w, "Service unavailable", http.StatusServiceUnavailable)
				return
			}
			http.Redirect(w, r, presentation.TaskQuestionWebPath(page.ID, page.Question), http.StatusSeeOther)
			return
		}
		if current.Name == "" {
			renderTaskPage(w, http.StatusUnauthorized, page)
			return
		}
		if r.PostForm.Get("action") == "logout" {
			b.remove(session)
			http.SetCookie(w, &http.Cookie{Name: browserCookie, Path: "/", MaxAge: -1,
				HttpOnly: true, Secure: strings.HasPrefix(origin[0], "https://"), SameSite: http.SameSiteLaxMode})
			http.Redirect(w, r, presentation.TaskWebPath(page.ID), http.StatusSeeOther)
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
	page.CanAdd = !view.Task.Stopped && current.HasScope(ports.OpInputAdd) && slices.Contains(
		[]string{"queued", "pending", "waiting_input", "blocked", "running"}, view.Task.Status)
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
		if product := r.PostForm.Get("product_id"); product != "" {
			args["product_id"], args["run_id"] = product, r.PostForm.Get("run_id")
			args["generation"], args["input_sha256"] = r.PostForm.Get("generation"), r.PostForm.Get("input_sha256")
		}
	case "input_add":
		op = ports.OpInputAdd
		args["text"] = r.PostForm.Get("text")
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

func (b *taskBrowser) principal(r *http.Request, required ports.Operation) (auth.Principal, ports.SHA256) {
	cookie, err := r.Cookie(browserCookie)
	if err != nil || len(cookie.Value) != 64 {
		return auth.Principal{}, ""
	}
	key := contract.SHA256([]byte(cookie.Value))
	b.mu.Lock()
	s := b.sessions[key]
	b.mu.Unlock()
	p := b.service.Config.Principals[s.principal]
	if !p.Personal || !p.HasScope(required) || !time.Now().Before(s.expires) ||
		contract.SHA256([]byte(p.Token)) != s.token {
		return auth.Principal{}, key
	}
	if !b.activeSession(r.Context(), p) {
		return auth.Principal{}, key
	}
	return p, key
}

func (b *taskBrowser) remove(key ports.SHA256) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.sessions, key)
}

func (b *taskBrowser) login(w http.ResponseWriter, p auth.Principal, secure bool) bool {
	var raw [32]byte
	rand.Read(raw[:])
	value := hex.EncodeToString(raw[:])
	now := time.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	owned := 0
	for key, session := range b.sessions {
		if !now.Before(session.expires) {
			delete(b.sessions, key)
			continue
		}
		if session.principal == p.Name {
			owned++
		}
	}
	for owned >= maxSessionsPerPrincipal {
		var oldestKey ports.SHA256
		var oldestTime time.Time
		found := false
		for key, session := range b.sessions {
			if session.principal != p.Name {
				continue
			}
			if !found || session.created.Before(oldestTime) || (session.created.Equal(oldestTime) && key < oldestKey) {
				oldestKey, oldestTime, found = key, session.created, true
			}
		}
		if !found {
			break
		}
		delete(b.sessions, oldestKey)
		owned--
	}
	if len(b.sessions) >= maxBrowserSessions {
		return false
	}
	expires := now.Add(browserLifetime)
	b.sessions[contract.SHA256([]byte(value))] = browserSession{p.Name, contract.SHA256([]byte(p.Token)), now, expires}
	http.SetCookie(w, &http.Cookie{Name: browserCookie, Value: value, Path: "/", Expires: expires,
		HttpOnly: true, Secure: secure, SameSite: http.SameSiteLaxMode})
	return true
}
