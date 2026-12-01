package webhook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

const AutomationPath = "/webhooks/automation/"
const automationRequestTimeout = 5 * time.Second

type TriggerReceiver interface {
	ReceiveTrigger(context.Context, ports.ProjectID, string, ports.TriggerDelivery) (ports.TriggerReceipt, error)
}

type AutomationSource struct {
	Project    ports.ProjectID `json:"project_id"`
	Rule       string          `json:"rule"`
	Provider   string          `json:"provider"`
	Repository string          `json:"repository"`
	SecretEnv  string          `json:"secret_env"`
	OwnActors  []string        `json:"own_actors,omitempty"`
	secret     string
}

type AutomationIngress struct {
	Sources      map[string]AutomationSource
	Receiver     TriggerReceiver
	Slots        chan struct{}
	AllowedHosts map[string]bool
}

func (s AutomationSource) Binding() ports.SHA256 {
	actors := slices.Clone(s.OwnActors)
	slices.Sort(actors)
	digest, _ := contract.Digest([]any{"ato-trigger-source-v1", s.Project, s.Rule, s.Provider, s.Repository, slices.Compact(actors)})
	return digest
}

func LoadAutomationSource(name string, s AutomationSource) (AutomationSource, error) {
	if !contract.ValidAlias(name) || name == "manual" || name == "schedule" ||
		!contract.ValidID(string(s.Project), "project") || !contract.ValidAlias(s.Rule) ||
		!slices.Contains([]string{"github", "gitlab", "gitea", "forgejo", "synthetic"}, s.Provider) ||
		len(s.Repository) == 0 || len(s.Repository) > 512 || !contract.ValidAlias(s.SecretEnv) {
		return s, contract.Error(ports.ErrInvalidServerConfig, nil)
	}
	s.secret = os.Getenv(s.SecretEnv)
	if len(s.secret) < 16 || len(s.secret) > 4096 {
		return s, contract.Error(ports.ErrInvalidServerConfig, nil)
	}
	for _, actor := range s.OwnActors {
		if actor == "" || len(actor) > 128 {
			return s, contract.Error(ports.ErrInvalidServerConfig, nil)
		}
	}
	return s, nil
}

func (h AutomationIngress) Binding(project ports.ProjectID, rule, name string) ports.SHA256 {
	s, ok := h.Sources[name]
	if !ok || s.Project != project || s.Rule != rule {
		return ""
	}
	return s.Binding()
}

func (h AutomationIngress) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if len(h.AllowedHosts) > 0 && !h.AllowedHosts[strings.ToLower(r.Host)] {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	name, ok := strings.CutPrefix(r.URL.Path, AutomationPath)
	s, exists := h.Sources[name]
	if !ok || !exists || h.Receiver == nil || r.URL.RawQuery != "" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if h.Slots != nil {
		select {
		case h.Slots <- struct{}{}:
			defer func() { <-h.Slots }()
		default:
			http.Error(w, "service busy", http.StatusServiceUnavailable)
			return
		}
	}
	body := http.MaxBytesReader(w, r.Body, 1<<20)
	defer body.Close()
	raw, err := io.ReadAll(body)
	var max *http.MaxBytesError
	if errors.As(err, &max) {
		http.Error(w, "event too large", http.StatusRequestEntityTooLarge)
		return
	}
	if err != nil {
		http.Error(w, "invalid event", http.StatusBadRequest)
		return
	}
	event, err := s.verify(name, r.Header, raw)
	switch {
	case errors.Is(err, errUnverified):
		http.Error(w, "unverified event", http.StatusUnauthorized)
		return
	case err != nil:
		http.Error(w, "invalid event", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), automationRequestTimeout)
	defer cancel()
	receipt, err := h.Receiver.ReceiveTrigger(ctx, s.Project, s.Rule, event)
	if err != nil {
		var api *ports.APIError
		switch {
		case errors.As(err, &api) && api.Code == ports.ErrRequestConflict:
			http.Error(w, "conflicting delivery", http.StatusConflict)
		case errors.As(err, &api) && (api.Code == ports.ErrForbidden || api.Code == ports.ErrNotFound):
			http.Error(w, "source unavailable", http.StatusNotFound)
		default:
			http.Error(w, "admission unavailable", http.StatusServiceUnavailable)
		}
		return
	}
	// Provider callers need acknowledgements and the delivery receipt only.
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(map[string]string{"receipt": string(receipt.ID), "state": receipt.State})
}

func once(h http.Header, key string) string {
	v := h.Values(key)
	if len(v) != 1 {
		return ""
	}
	return v[0]
}

func signature(secret string, raw []byte, received, prefix string) bool {
	encoded, ok := strings.CutPrefix(received, prefix)
	if !ok || len(encoded) != sha256.Size*2 {
		return false
	}
	in, err := hex.DecodeString(encoded)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(raw)
	return hmac.Equal(in, mac.Sum(nil))
}

func (s AutomationSource) verify(name string, h http.Header, raw []byte) (out ports.TriggerDelivery, err error) {
	var id, event string
	var auth bool
	switch s.Provider {
	case "github":
		id, event = once(h, "X-GitHub-Delivery"), once(h, "X-GitHub-Event")
		auth = signature(s.secret, raw, once(h, "X-Hub-Signature-256"), "sha256=")
	case "gitlab":
		id, event = once(h, "Idempotency-Key"), once(h, "X-Gitlab-Event")
		if id == "" {
			id = once(h, "X-Gitlab-Event-UUID")
		}
		auth = hmac.Equal([]byte(s.secret), []byte(once(h, "X-Gitlab-Token")))
	case "gitea", "forgejo":
		id, event = once(h, "X-Gitea-Delivery"), once(h, "X-Gitea-Event")
		digest := once(h, "X-Gitea-Signature")
		if s.Provider == "forgejo" && id == "" {
			id, event, digest = once(h, "X-Forgejo-Delivery"), once(h, "X-Forgejo-Event"), once(h, "X-Forgejo-Signature")
		}
		auth = signature(s.secret, raw, digest, "")
	case "synthetic":
		auth = signature(s.secret, raw, once(h, "X-ATO-Signature-256"), "sha256=")
	}
	if !auth || s.secret == "" {
		return out, errUnverified
	}
	var m struct {
		ID         string `json:"delivery_id"`
		Event      string `json:"event"`
		Repository struct {
			Name string `json:"full_name"`
		} `json:"repository"`
		RepositoryName string `json:"repository_name"`
		Action         string `json:"action"`
		Actor          string `json:"actor"`
		UserName       string `json:"user_username"`
		Sender         struct {
			Login    string `json:"login"`
			UserName string `json:"username"`
		} `json:"sender"`
		User struct {
			UserName string `json:"username"`
		} `json:"user"`
		Project struct {
			Name string `json:"path_with_namespace"`
		} `json:"project"`
		ObjectKind string `json:"object_kind"`
		Object     struct {
			Action string `json:"action"`
		} `json:"object_attributes"`
	}
	if !decodeObject(raw, &m) {
		return out, errors.New("invalid webhook body")
	}
	repo, actor, action := m.Repository.Name, m.Sender.Login, m.Action
	switch s.Provider {
	case "synthetic":
		id, event, repo, actor, action = m.ID, m.Event, m.RepositoryName, m.Actor, ""
	case "gitlab":
		event, repo, actor, action = m.ObjectKind, m.Project.Name, m.User.UserName, m.Object.Action
		if actor == "" {
			actor = m.UserName
		}
	default:
		if actor == "" {
			actor = m.Sender.UserName
		}
	}
	if action != "" {
		event += "." + action
	}
	if !contract.ValidRequestKey(id) || !contract.ValidRequestKey(event) || repo != s.Repository {
		return out, errors.New("webhook binding or delivery is invalid")
	}
	return ports.TriggerDelivery{Source: name, ID: id, Event: event, ObservedBody: contract.SHA256(raw),
		SourceBinding: s.Binding(), Self: actor != "" && slices.Contains(s.OwnActors, actor)}, nil
}
