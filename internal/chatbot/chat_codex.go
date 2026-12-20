package chatbot

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/webhook"
	"github.com/pelletier/go-toml/v2"
	"golang.org/x/sys/unix"
)

// Authorize only the strictly pinned inference request. Credentials stay in
// the operator's existing file and the outbound TLS request. No CLI, plugin,
// native conversation, or tool execution authority crosses this boundary.
func (s *chatSettings) authorizeCodex(req *http.Request) error {
	bad := errors.New("configured Codex inference provider is unavailable or changed")
	if req.Method != http.MethodPost || req.URL.String() != s.endpoint || req.URL.Scheme != "https" {
		return bad
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return bad
	}
	path := filepath.Join(home, ".codex", "config.toml")
	f, err := platform.OpenNoFollow(path)
	if err != nil {
		return bad
	}
	defer f.Close()
	var st unix.Stat_t
	if unix.Fstat(int(f.Fd()), &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Mode&0077 != 0 || int(st.Uid) != os.Geteuid() {
		return bad
	}
	const limit = 1 << 20
	raw, err := platform.ReadRegular(f, limit)
	if err != nil || len(raw) > limit {
		return bad
	}
	var cfg struct {
		Provider  string `toml:"model_provider"`
		Providers map[string]struct {
			Base    string            `toml:"base_url"`
			Wire    string            `toml:"wire_api"`
			Token   string            `toml:"experimental_bearer_token"`
			Headers map[string]string `toml:"http_headers"`
		} `toml:"model_providers"`
	}
	if toml.Unmarshal(raw, &cfg) != nil || cfg.Provider != s.codexProvider {
		return bad
	}
	p := cfg.Providers[cfg.Provider]
	if p.Wire != "responses" || strings.TrimSuffix(p.Base, "/")+"/responses" != s.endpoint ||
		!webhook.Visible(p.Token, 8192) || strings.ContainsRune(p.Token, ' ') {
		return bad
	}
	for name, value := range p.Headers {
		if !strings.EqualFold(name, "x-openai-actor-authorization") || !webhook.Visible(value, 8192) {
			return bad
		}
		req.Header.Set(name, value)
	}
	req.Header.Set("Authorization", "Bearer "+p.Token)
	return nil
}
