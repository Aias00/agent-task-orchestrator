// Package webhook admits authenticated provider events and submits frozen tasks to ATO.
package webhook

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

const (
	feishuPath     = "/webhooks/feishu"
	submitPath     = "/api/v1/tasks"
	maxConfigBytes = 512 << 10
	maxSpecBytes   = 32 << 10
	maxEventBytes  = 128 << 10
	maxTaskBytes   = 2048
)

type config struct {
	Listen        string                        `json:"listen"`
	StateDir      string                        `json:"state_dir"`
	ATOURL        string                        `json:"ato_url"`
	TaskWebURL    string                        `json:"task_web_url,omitempty"`
	ATOTokenEnv   string                        `json:"ato_token_env"`
	Feishu        feishuConfig                  `json:"feishu"`
	Routes        map[string]routeConfig        `json:"routes,omitempty"`
	ProjectGroups map[string]projectGroupConfig `json:"project_groups,omitempty"`
	DirectRoutes  []routeConfig                 `json:"direct_routes,omitempty"`
	Conversation  json.RawMessage               `json:"conversation,omitempty"`
	Telegram      *telegramConfig               `json:"telegram,omitempty"`
}

type feishuConfig struct {
	NotificationOutbox      bool   `json:"notification_outbox,omitempty"`
	AcceptGroupText         bool   `json:"accept_group_text,omitempty"`
	AllowUnlistedGroupChats bool   `json:"allow_unlisted_group_chats,omitempty"`
	AppID                   string `json:"app_id"`
	AppSecretEnv            string `json:"app_secret_env,omitempty"`
	TenantKey               string `json:"tenant_key"`
	BotOpenID               string `json:"bot_open_id"`
	EncryptKeyEnv           string `json:"encrypt_key_env"`
	VerificationTokenEnv    string `json:"verification_token_env"`
}

type routeConfig struct {
	Project       ports.ProjectID `json:"project_id,omitempty"`
	SenderOpenIDs []string        `json:"sender_open_ids"`
	TaskIDs       []string        `json:"task_ids,omitempty"`
	Repo          string          `json:"repo"`
	Node          string          `json:"node,omitempty"`
	Spec          json.RawMessage `json:"spec"`
}

type settings struct {
	listen             string
	stateDir           string
	endpoint           string
	taskWebURL         string
	token              string
	feishu             feishuAdapter
	feishuSecret       string
	notificationOutbox bool
	routes             map[string]route
	directRoutes       map[string]route
	groups             map[string]projectGroup
	openGroup          projectGroup
	conversation       json.RawMessage
	chat               ChatRuntime
	chatAccess         chatAccess
	hostSecrets        []string
	telegram           *telegramSettings
}

type route struct {
	project   ports.ProjectID
	senders   map[string]bool
	taskIDs   map[string]bool
	repo      string
	node      string
	spec      map[string]json.RawMessage
	worker    map[string]json.RawMessage
	objective string
}

func loadSettings(path string) (settings, error) {
	var cfg config
	f, err := os.Open(path)
	if err != nil {
		return settings{}, errors.New("cannot open webhook config")
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxConfigBytes+1))
	if err != nil || len(b) > maxConfigBytes {
		return settings{}, errors.New("cannot read webhook config within size limit")
	}
	if _, err := (contract.Codec{}).StrictObject(b, ports.ErrInvalidJSON); err != nil {
		return settings{}, errors.New("webhook config must be a JSON object with unique keys")
	}
	decoder := json.NewDecoder(bytes.NewReader(b))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&cfg) != nil {
		return settings{}, errors.New("invalid webhook config fields")
	}
	return compileSettings(cfg)
}

func compileSettings(cfg config) (settings, error) {
	if cfg.Listen == "" {
		cfg.Listen = "127.0.0.1:8770"
	}
	host, port, err := net.SplitHostPort(cfg.Listen)
	if err != nil || !net.ParseIP(host).IsLoopback() || !validPort(port) {
		return settings{}, errors.New("listen must use a loopback IP and an explicit TCP port")
	}
	if !validStateDir(cfg.StateDir) {
		return settings{}, errors.New("state_dir must be an absolute, dedicated directory")
	}
	base, err := serviceBaseURL(cfg.ATOURL, true)
	if err != nil {
		return settings{}, fmt.Errorf("ato_url %w", err)
	}
	var webBase string
	if cfg.TaskWebURL != "" {
		web, err := serviceBaseURL(cfg.TaskWebURL, true)
		if err != nil {
			return settings{}, fmt.Errorf("task_web_url %w", err)
		}
		webBase = web.String()
	}
	token, err := secret(cfg.ATOTokenEnv, "ato_token_env")
	if err != nil || strings.ContainsAny(token, " \t") {
		return settings{}, errors.New("ato_token_env must name a bearer credential without whitespace")
	}
	base.Path += submitPath
	out := settings{listen: cfg.Listen, stateDir: cfg.StateDir, endpoint: base.String(), token: token, taskWebURL: webBase, hostSecrets: []string{token}}
	if cfg.Telegram != nil {
		out.telegram, err = compileTelegram(*cfg.Telegram)
		if err != nil {
			return settings{}, err
		}
		out.hostSecrets = append(out.hostSecrets, out.telegram.token)
	}
	if (len(cfg.Conversation) == 0 || bytes.Equal(cfg.Conversation, []byte("null"))) && cfg.Feishu == (feishuConfig{}) && len(cfg.Routes)+len(cfg.ProjectGroups)+len(cfg.DirectRoutes) == 0 && out.telegram != nil {
		return out, nil
	}
	if (cfg.Feishu.TenantKey != "" && !contract.ValidToken(cfg.Feishu.TenantKey)) || !feishuID(cfg.Feishu.AppID, "cli_") ||
		!feishuID(cfg.Feishu.BotOpenID, "ou_") {
		return settings{}, errors.New("invalid Feishu tenant_key, app_id or bot_open_id")
	}
	key, err := secret(cfg.Feishu.EncryptKeyEnv, "encrypt_key_env")
	if err != nil {
		return settings{}, err
	}
	verify, err := secret(cfg.Feishu.VerificationTokenEnv, "verification_token_env")
	if err != nil {
		return settings{}, err
	}
	var appSecret string
	if cfg.Feishu.AppSecretEnv != "" {
		appSecret, err = secret(cfg.Feishu.AppSecretEnv, "app_secret_env")
		if err != nil {
			return settings{}, err
		}
	}
	if cfg.Feishu.NotificationOutbox && (appSecret == "" || cfg.Feishu.TenantKey == "" || webBase == "") {
		return settings{}, errors.New("notification_outbox requires app_secret_env, tenant_key and task_web_url")
	}
	out.notificationOutbox = cfg.Feishu.NotificationOutbox
	if n := len(cfg.Routes) + len(cfg.DirectRoutes) + len(cfg.ProjectGroups); n == 0 || n > 64 {
		return settings{}, errors.New("configure between 1 and 64 chat or direct routes")
	}
	routes := make(map[string]route, len(cfg.Routes))
	for chat, item := range cfg.Routes {
		if !feishuID(chat, "oc_") {
			return settings{}, errors.New("invalid Feishu chat route ID")
		}
		r, err := compileRoute(item)
		if err != nil {
			return settings{}, fmt.Errorf("invalid chat route %q: %w", chat, err)
		}
		routes[chat] = r
	}
	directRoutes := make(map[string]route)
	for i, item := range cfg.DirectRoutes {
		r, err := compileRoute(item)
		if err != nil {
			return settings{}, fmt.Errorf("invalid direct_routes[%d]: %w", i, err)
		}
		for sender := range r.senders {
			if _, exists := directRoutes[sender]; exists {
				return settings{}, errors.New("each direct sender must have exactly one default route")
			}
			directRoutes[sender] = r
		}
	}
	groups, open, err := compileGroups(cfg.ProjectGroups, directRoutes, appSecret)
	if err != nil {
		return settings{}, err
	}
	adapter := newFeishu(cfg.Feishu.TenantKey, cfg.Feishu.AppID, cfg.Feishu.BotOpenID, key, verify)
	if cfg.Feishu.TenantKey == "" && (open == nil || len(cfg.Routes)+len(cfg.DirectRoutes)+len(groups) > 0) {
		return settings{}, errors.New("tenant_key is required unless only an open private project group is configured")
	}
	if cfg.Feishu.AllowUnlistedGroupChats && open == nil {
		return settings{}, errors.New("allow_unlisted_group_chats requires a project group with allow_any_sender")
	}
	adapter.openChats = cfg.Feishu.AllowUnlistedGroupChats
	adapter.acceptGroupText = cfg.Feishu.AcceptGroupText
	adapter.openPrivate = open != nil
	out.hostSecrets = append(out.hostSecrets, key, verify, appSecret)
	out.conversation = cfg.Conversation
	out.feishu, out.feishuSecret = adapter, appSecret
	out.routes, out.directRoutes, out.groups, out.openGroup = routes, directRoutes, groups, open
	return out, nil
}

// feishuRoute applies the same current grants at admission and when handling a
// deferred conversation. An explicit chat route takes precedence, even on denial.
func (cfg settings) feishuRoute(m message) (route, bool) {
	if cfg.feishu.app == "" || m.app != cfg.feishu.app || m.tenant != cfg.feishu.tenant {
		return route{}, false
	}
	if r, ok := cfg.routes[m.chat]; ok {
		return r, r.senders[m.sender]
	}
	if m.direct {
		r, ok := cfg.directRoutes[m.sender]
		return r, ok
	}
	return route{}, false
}

func (cfg settings) allows(m message, repo string) bool {
	if g := cfg.groupFor(m); g != nil {
		_, allowed := g[repo]
		return repo == "" || allowed
	}
	r, ok := cfg.messageRoute(m)
	return ok && r.repo == repo
}

func (cfg settings) messageRoute(m message) (route, bool) {
	switch {
	case m.provider == "feishu":
		return cfg.feishuRoute(m)
	case m.provider == "telegram" && cfg.telegram != nil && m.app == cfg.telegram.bot && m.tenant == "":
		r, ok := cfg.telegram.routes[m.chat]
		return r, ok && r.senders[m.sender]
	default:
		return route{}, false
	}
}

func feishuSender(id string) bool { return feishuID(id, "ou_") }

func compileRoute(cfg routeConfig) (route, error) {
	return compileTaskRoute(cfg, false)
}

func compileTaskRoute(cfg routeConfig, anySender bool) (route, error) {
	return compileChannelRoute(cfg, feishuSender, anySender)
}

func compileChannelRoute(cfg routeConfig, validSender func(string) bool, anySender bool) (route, error) {
	var r route
	if cfg.Repo == "" && cfg.Node != "" ||
		cfg.Repo != "" && !contract.ValidAlias(cfg.Repo) || cfg.Node != "" && !contract.ValidAlias(cfg.Node) ||
		(!anySender && len(cfg.SenderOpenIDs) == 0) || len(cfg.SenderOpenIDs) > 128 {
		return r, errors.New("invalid repo alias, node alias or sender list size")
	}
	if cfg.Project != "" && !contract.ValidID(string(cfg.Project), "project") {
		return r, errors.New("invalid project_id")
	}
	r.project = cfg.Project
	r.repo = cfg.Repo
	r.node = cfg.Node
	if cfg.Project != "" && !contract.ValidID(string(cfg.Project), "project") {
		return r, errors.New("invalid project_id")
	}
	r.project = cfg.Project
	r.senders = make(map[string]bool, len(cfg.SenderOpenIDs))
	for _, id := range cfg.SenderOpenIDs {
		if !validSender(id) || r.senders[id] {
			return route{}, errors.New("invalid or duplicate sender ID")
		}
		r.senders[id] = true
	}
	if len(cfg.TaskIDs) > 128 {
		return route{}, errors.New("too many existing task IDs")
	}
	r.taskIDs = make(map[string]bool, len(cfg.TaskIDs))
	for _, id := range cfg.TaskIDs {
		if !contract.ValidID(id, "task") || r.taskIDs[id] {
			return route{}, errors.New("invalid or duplicate task ID")
		}
		r.taskIDs[id] = true
	}
	if len(cfg.Spec) > maxSpecBytes || json.Unmarshal(cfg.Spec, &r.spec) != nil {
		return route{}, errors.New("invalid or oversized spec")
	}
	for field := range r.spec {
		switch field {
		case "schema_version", "repo", "base_ref", "worker_contract", "reviewer", "worktree", "guardrails", "materials":
		default:
			return route{}, errors.New("spec fields must belong to a standalone task")
		}
	}
	var version int
	var repo, base, scope, authorization string
	var acceptance []json.RawMessage
	if cfg.Repo == "" {
		if _, _, err := contract.NormalizeWorkspace(ports.SpecSource{RawSpec: cfg.Spec}, ports.Repository{}); err != nil {
			return route{}, errors.New("invalid task workspace spec")
		}
	} else if json.Unmarshal(r.spec["repo"], &repo) != nil || repo != cfg.Repo ||
		json.Unmarshal(r.spec["base_ref"], &base) != nil || !contract.ValidOID(ports.GitOID(base)) {
		return route{}, errors.New("Git task needs a matching repository and full base commit")
	}
	if json.Unmarshal(r.spec["schema_version"], &version) != nil || version != 1 ||
		json.Unmarshal(r.spec["worker_contract"], &r.worker) != nil ||
		json.Unmarshal(r.worker["objective"], &r.objective) != nil ||
		json.Unmarshal(r.worker["scope"], &scope) != nil || !nonblank(scope) ||
		json.Unmarshal(r.worker["authorization"], &authorization) != nil || !nonblank(authorization) ||
		json.Unmarshal(r.worker["acceptance"], &acceptance) != nil || len(acceptance) == 0 || len(acceptance) > 64 ||
		!nonblank(r.objective) || len(r.objective) > 8192 {
		return route{}, errors.New("spec needs version 1 and a worker contract")
	}
	return r, nil
}

func nonblank(s string) bool {
	return strings.TrimSpace(s) != "" && !strings.ContainsRune(s, 0)
}

func validPort(s string) bool {
	p, err := strconv.ParseUint(s, 10, 16)
	return err == nil && p > 0
}

func serviceBaseURL(raw string, allowBasePath bool) (*url.URL, error) {
	bad := errors.New("must be an HTTPS or loopback HTTP origin with an optional ATO base path")
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 2048 || u.Hostname() == "" || u.User != nil ||
		u.RawPath != "" || u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "#") ||
		(u.Port() != "" && !validPort(u.Port())) ||
		(u.Scheme != "https" && (u.Scheme != "http" || !net.ParseIP(u.Hostname()).IsLoopback())) {
		return nil, bad
	}
	u.Path, err = normalizeBasePath(u.Path)
	if err != nil || !allowBasePath && u.Path != "" {
		return nil, bad
	}
	return u, nil
}

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)

func secret(name, field string) (string, error) {
	var value string
	if envName.MatchString(name) {
		value = os.Getenv(name)
	}
	if !visible(value, 4096) || strings.TrimSpace(value) != value {
		return "", fmt.Errorf("%s must name a nonempty secret environment variable", field)
	}
	return value, nil
}

func feishuID(id, prefix string) bool {
	suffix, ok := strings.CutPrefix(id, prefix)
	return ok && contract.ValidToken(suffix)
}

func visible(value string, max int) bool {
	return len(value) > 0 && len(value) <= max &&
		strings.IndexFunc(value, func(r rune) bool { return r < ' ' || r > '~' }) == -1
}

func validStateDir(path string) bool {
	return len(path) <= 4096 && filepath.IsAbs(path) && filepath.Clean(path) != "/" && !strings.ContainsRune(path, 0)
}

const maxBasePathSegmentLen = 64

var basePathSegment = regexp.MustCompile(`^[A-Za-z0-9._~-]+$`)

// normalizeBasePath validates a mount path and removes its optional trailing slash.
func normalizeBasePath(path string) (string, error) {
	if path == "" || path == "/" {
		return "", nil
	}
	segment, ok := strings.CutPrefix(strings.TrimSuffix(path, "/"), "/")
	if !ok || len(segment) > maxBasePathSegmentLen || segment == "." || segment == ".." || !basePathSegment.MatchString(segment) {
		return "", errors.New("base path must be / or a single URL path segment (<=64 chars) using letters, digits, '.', '_', '~', or '-'")
	}
	return "/" + segment, nil
}
