package http

import (
	"bytes"
	"encoding/json"
	"mime"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/validate"
)

const boardSessionHeader = "ATO-Board-Session"
const boardPath = workbenchPath + "/board"
const workbenchAPIPath = workbenchPath + "/api/v1/"
const boardCSP = "default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self'; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'"

var executionBoardRoute = catalog.ExecutionBoardRoute

func boardTaskOperation(op ports.Operation, actions bool) bool {
	switch op {
	case ports.OpRepositories, ports.OpNodes, ports.OpTaskSurface, ports.OpExecutionBoard, ports.OpBoardNotificationRead, ports.OpStatus, ports.OpActivity, ports.OpInbox, ports.OpTrace, ports.OpEvidence,
		ports.OpDiff, ports.OpReviews, ports.OpActionItems, ports.OpInputList, ports.OpDecisionReceipt, ports.OpTaskGoal, ports.OpTaskBrief, ports.OpTaskChanges, ports.OpTaskEvent, catalog.TaskDeliveryFacts, catalog.ViewList, catalog.ViewSave,
		ports.OpGithubBoard:
		return true
	case ports.OpAnswer, ports.OpResume, ports.OpStop, ports.OpInputAdd, ports.OpValidate,
		ports.OpGithubSync, ports.OpGithubRepoAdd, ports.OpGithubRepoUpdate, ports.OpGithubRepoRemove:
		return actions
	}
	return false
}

// This page identifier is not a credential. Only the authenticated Cookie
// establishes the principal. A previous page cannot act as a later login.
func (s browserSession) boardBinding() string {
	return string(contract.SHA256([]byte("ato-board-session-v1:" + s.Nonce)))
}

func (s browserSession) bindBoardRequest(w http.ResponseWriter, r *http.Request) bool {
	binding := s.boardBinding()
	expected := r.Header.Values(boardSessionHeader)
	// EventSource cannot set custom headers. Consume its optional binding
	// before validating the ordinary activity arguments.
	if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/activity/stream") {
		q := r.URL.Query()
		if q.Has("board_session") {
			expected = append(expected, q["board_session"]...)
			q.Del("board_session")
			r.URL.RawQuery = q.Encode()
		}
	}
	if len(expected) > 0 && (len(expected) != 1 || expected[0] != binding) {
		write(w, envelope.Fail(ports.ErrAuthRequired, "", nil))
		return false
	}
	w.Header().Set(boardSessionHeader, binding)
	return true
}

type boardCapabilities struct {
	DefaultNode ports.NodeID `json:"default_node,omitempty"`
	Sources     []string     `json:"task_sources,omitempty"`
	Actions     bool         `json:"can_act"`
	Submit      bool         `json:"can_submit"`
	Control     bool         `json:"can_control"`
	Answer      bool         `json:"can_answer"`
}

func (b *taskBrowser) boardCapabilities(cfg auth.Config, p auth.Principal) boardCapabilities {
	available := func(op ports.Operation) bool {
		return cfg.ExecutionBoardActions && p.HasScope(op) && b.service.Ops[op].Operation == op
	}
	control := available(ports.OpResume) || available(ports.OpStop) || available(ports.OpInputAdd)
	answer := available(ports.OpAnswer)
	var ids []string
	if registry := p.TaskSources; registry != nil {
		ids = append(ids, registry.Local)
		for _, cluster := range registry.Clusters {
			ids = append(ids, cluster.ID)
		}
	}
	caps := boardCapabilities{Sources: ids, Actions: control || answer, Control: control, Answer: answer,
		Submit: available(ports.OpSubmit) && p.HasScope(ports.OpRepositories)}
	if caps.Submit {
		caps.DefaultNode = b.service.Gateway.Backend.DefaultNode
	}
	return caps
}

func (b *taskBrowser) serveBoard(w http.ResponseWriter, r *http.Request) {
	cfg := b.service.requestConfig(r.Context())
	if !cfg.ExecutionBoardEnabled {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Security-Policy", boardCSP)
	// Browsers serialize the Origin of a same-origin form POST as null when
	// the page uses no-referrer. Keep external referrers suppressed while
	// allowing the login form to satisfy the existing strict Origin check.
	w.Header().Set("Referrer-Policy", "same-origin")
	w.Header().Add("Vary", "Cookie")
	relative := strings.TrimPrefix(r.URL.Path, boardPath+"/")
	asset := strings.HasPrefix(relative, "assets/")
	p, session := b.principal(r, "")
	page := r.URL.Path == boardPath || relative == "" || path.Clean("/"+relative) == "/"+relative &&
		!strings.Contains(relative, ".") && !strings.Contains(relative, "\\") && relative != "assets" &&
		relative != "api" && !strings.HasPrefix(relative, "api/")
	if asset && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		if p.Name == "" {
			http.NotFound(w, r)
			return
		}
		b.service.ExecutionBoardAssets.serve(w, r, relative)
		return
	}
	if !page || r.Method != http.MethodPost && !boardNavigation(r, r.URL.Path == boardPath || relative == "") {
		http.NotFound(w, r)
		return
	}
	mount := b.basePath + boardPath + "/"
	status, message := http.StatusOK, ""
	switch r.Method {
	case http.MethodPost:
		if !isFormURLEncoded(r) {
			http.Error(w, "Bad request", http.StatusBadRequest)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, min(cfg.MaxBodyBytes, 32<<10))
		if err := r.ParseForm(); err != nil {
			http.Error(w, "Bad request", http.StatusBadRequest)
			return
		}
		secure := strings.HasPrefix(r.Header.Get("Origin"), "https://")
		switch r.PostForm.Get("action") {
		case "login":
			limiter := b.loginLimiter()
			clientKey := b.loginClientKey(r)
			if retryAfter, ok := limiter.allow(clientKey); !ok {
				writeRetryAfter(w, retryAfter)
				status, message = http.StatusTooManyRequests, "登录尝试过于频繁，请稍后重试。"
				p = auth.Principal{}
				break
			}
			loggedIn, err := b.authenticate(r.Context(), r.PostForm.Get("credential"))
			if err != nil {
				limiter.recordFailure(clientKey)
				status, message = http.StatusUnauthorized, "个人凭据无效。"
				p = auth.Principal{}
				break
			}
			if err := b.revoke(session); err != nil {
				http.Error(w, "Service unavailable", http.StatusServiceUnavailable)
				return
			}
			if !b.login(w, loggedIn, secure) {
				http.Error(w, "Service unavailable", http.StatusServiceUnavailable)
				return
			}
			limiter.reset(clientKey)
		case "logout":
			if err := b.logout(w, session, secure); err != nil {
				http.Error(w, "Service unavailable", http.StatusServiceUnavailable)
				return
			}
		default:
			http.Error(w, "Bad request", http.StatusBadRequest)
			return
		}
		if status == http.StatusOK {
			target := b.basePath + r.URL.EscapedPath()
			if r.URL.RawQuery != "" {
				target += "?" + r.URL.RawQuery
			}
			http.Redirect(w, r, target, http.StatusSeeOther)
			return
		}
	case http.MethodGet, http.MethodHead:
		if p.Name == "" {
			status = http.StatusUnauthorized
		}
	default:
		w.Header().Set("Allow", "GET, HEAD, POST")
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	view := struct {
		Mount, API, Entry, Message, Session string
		Preload, CSS                        []string
		boardCapabilities
		ReadViews, SaveViews bool
		Validate, Cluster    bool
	}{
		Session: session.boardBinding(), Mount: mount, API: b.basePath + workbenchAPIPath, Message: message, boardCapabilities: b.boardCapabilities(cfg, p), Cluster: b.service.Cluster,
		ReadViews: b.service.Gateway.Backend.Workbench != nil && p.HasScope(catalog.ViewList),
		SaveViews: b.service.Gateway.Backend.Workbench != nil && p.HasScope(catalog.ViewSave),
		Validate:  cfg.ExecutionBoardActions && p.HasScope(ports.OpValidate) && b.service.Ops[ports.OpValidate].Operation != "",
	}
	if status == http.StatusOK {
		assets := b.service.ExecutionBoardAssets
		if assets == nil {
			http.Error(w, "Execution board release unavailable", http.StatusServiceUnavailable)
			return
		}
		view.Entry, view.Preload, view.CSS = assets.entry, assets.preload, assets.css
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_ = boardPage.Execute(w, view)
	}
}

func boardNavigation(r *http.Request, root bool) bool {
	if mode := r.Header.Get("Sec-Fetch-Mode"); mode != "" {
		return mode == "navigate"
	}
	accept := r.Header.Get("Accept")
	if root && accept == "" {
		return true
	}
	for media := range strings.SplitSeq(accept, ",") {
		kind, params, err := mime.ParseMediaType(strings.TrimSpace(media))
		if err == nil && kind == "text/html" && params["q"] != "0" {
			return true
		}
	}
	return false
}

// Reserve the response order before reading the snapshot. The counter is local
// to the HTTP service. Cache validators ignore it and the ingress attempt ID.
func (s *Service) nextBoardSequence() ports.Revision {
	now := time.Now().UnixMicro()
	for {
		last := s.boardSequence.Load()
		next := max(now, last+1)
		if s.boardSequence.CompareAndSwap(last, next) {
			return ports.Revision(next)
		}
	}
}

func (s *Service) writeExecutionBoard(w http.ResponseWriter, r *http.Request, caller ports.Caller, args map[string]any, res envelope.Result, sequence ports.Revision) int {
	var page map[string]json.RawMessage
	if json.Unmarshal(res.Data, &page) != nil || page == nil {
		write(w, envelope.Fail(ports.ErrInternal, "", nil))
		return http.StatusInternalServerError
	}
	cfg := s.requestConfig(r.Context())
	delete(page, "snapshot_sequence")
	payload, _ := json.Marshal(page)
	selectors := any(args)
	if query, err := validate.ExecutionBoardQuery(args); err == nil {
		selectors = query
	}
	identity, _ := json.Marshal([]any{caller.Authority, caller.Principal, cfg.Generation(), selectors, contract.SHA256(payload)})
	etag := `"` + string(contract.SHA256(identity)) + `"`
	// A policy published during the read invalidates the in-flight response.
	if s.currentConfig().Generation() != cfg.Generation() {
		write(w, envelope.Fail(ports.ErrStaleRequest, "", nil))
		return http.StatusConflict
	}
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "private, no-cache")
	partial := len(page["source_errors"]) > 2 && !bytes.Equal(page["source_errors"], []byte("null"))
	if partial {
		w.Header().Del("ETag")
		w.Header().Set("Cache-Control", "private, no-store")
	}
	for _, header := range r.Header.Values("If-None-Match") {
		if partial {
			break
		}
		for token := range strings.SplitSeq(header, ",") {
			token = strings.TrimSpace(token)
			if strings.TrimPrefix(token, "W/") == etag {
				w.WriteHeader(http.StatusNotModified)
				return http.StatusNotModified
			}
		}
	}
	page["snapshot_sequence"], _ = json.Marshal(sequence)
	res.Data, _ = json.Marshal(page)
	envelope.WriteHTTP(w, res, http.StatusOK)
	return http.StatusOK
}
