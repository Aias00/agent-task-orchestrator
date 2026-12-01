// Package auth resolves principals, scopes, and HTTP request boundaries.
package auth

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

// Principal carries configured credentials and grants for one actor.
type Principal struct {
	Name          ports.PrincipalID
	Token         string
	Scopes        map[ports.Scope]bool
	Repos         map[ports.RepoAlias]bool
	WorktreeRepos map[ports.RepoAlias]bool
	Authority     ports.Authority
	DSHSession    ports.DSHSessionID
	Personal      bool // Explicitly enrolled for browser sign-in.
}

// HasScope reports whether the principal may invoke operations in a scope.
func (p Principal) HasScope(op ports.Operation) bool {
	return catalog.AllowsScope(op, p.Scopes)
}

// Config is the on-disk server configuration consumed by REST/MCP listeners.
type Config struct {
	StdioPrincipal  ports.PrincipalID
	CredentialNames []string
	AllowedHosts    map[string]bool
	AllowedOrigins  map[string]bool
	MaxBodyBytes    int64
	Principals      map[ports.PrincipalID]Principal
	Repositories    map[ports.RepoAlias]ports.Repository
	InsightPricing  ports.InsightPricing
}

// LocalCaller is the trusted OS operator used by the local CLI.
func LocalCaller() ports.Caller {
	return ports.Caller{Principal: "@local", Origin: ports.OriginCLI, Authority: ports.LocalAuthority}
}

// NetworkCaller builds a caller from an authenticated principal and origin.
func NetworkCaller(p Principal, origin ports.Origin, authority ports.Authority) ports.Caller {
	c := ports.Caller{Principal: p.Name, Origin: origin, Authority: authority}
	if origin == ports.OriginMCP && p.DSHSession.Valid() && p.Scopes[ports.ScopeRead] && p.Scopes[ports.ScopeControl] {
		c.DSHSession = p.DSHSession
	}
	return c
}

// AuthenticateBearer resolves a principal from an Authorization header value.
func (c *Config) AuthenticateBearer(header string) (Principal, error) {
	if header == "" {
		return Principal{}, &ports.APIError{Code: ports.ErrAuthRequired, Message: envelope.DefaultMessage(ports.ErrAuthRequired)}
	}
	const prefix = "Bearer "
	if !strings.HasPrefix(header, prefix) {
		return Principal{}, &ports.APIError{Code: ports.ErrAuthRequired, Message: envelope.DefaultMessage(ports.ErrAuthRequired)}
	}
	token := header[len(prefix):]
	if len(token) == 0 || len(token) > 4096 {
		return Principal{}, &ports.APIError{Code: ports.ErrAuthRequired}
	}
	if p, matched := matchBearerDigest(c.Principals, sha256.Sum256([]byte(token)), subtle.ConstantTimeCompare); matched {
		return p, nil
	}
	return Principal{}, &ports.APIError{Code: ports.ErrAuthRequired, Message: envelope.DefaultMessage(ports.ErrAuthRequired)}
}

func matchBearerDigest(principals map[ports.PrincipalID]Principal, received [sha256.Size]byte, compare func([]byte, []byte) int) (Principal, bool) {
	var matched Principal
	found := false
	for _, p := range principals {
		expected := sha256.Sum256([]byte(p.Token))
		if compare(received[:], expected[:]) == 1 {
			matched, found = p, true
		}
	}
	return matched, found
}

// Boundary enforces Host/Origin/header policy before handing the request to handlers.
type Boundary struct {
	Config  Config
	Handler http.Handler
	Reject  func(*http.Request, Principal, envelope.Result) envelope.Result
}

func (b *Boundary) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	deny := func(p Principal, res envelope.Result) {
		if b.Reject != nil {
			res = b.Reject(r, p, res)
		}
		if res.Error != nil && res.Error.Code == ports.ErrAuthRequired {
			w.Header().Set("WWW-Authenticate", "Bearer")
		}
		writeEnvelope(w, res, 0)
	}
	headers := map[string]string{}
	for k, vals := range r.Header {
		kl := strings.ToLower(k)
		if kl != "host" && kl != "origin" && kl != "authorization" && kl != "content-length" &&
			kl != "idempotency-key" && kl != "content-type" {
			continue
		}
		if len(vals) > 1 {
			deny(Principal{}, envelope.Fail(ports.ErrUsage, "", nil))
			return
		}
		if len(vals) == 1 {
			headers[kl] = vals[0]
		}
	}
	host := strings.ToLower(r.Host)
	if !b.Config.AllowedHosts[host] {
		deny(Principal{}, envelope.Fail(ports.ErrForbidden, "", nil))
		return
	}
	if origin := headers["origin"]; origin != "" && !b.Config.AllowedOrigins[origin] {
		deny(Principal{}, envelope.Fail(ports.ErrForbidden, "", nil))
		return
	}
	principal, err := b.Config.AuthenticateBearer(headers["authorization"])
	if err != nil {
		deny(Principal{}, envelope.FromError(err))
		return
	}
	if b.Config.MaxBodyBytes > 0 && r.ContentLength > b.Config.MaxBodyBytes {
		deny(principal, envelope.Fail(ports.ErrBodyTooLarge, "", nil))
		return
	}
	if cl := headers["content-length"]; cl != "" {
		if n, err := parseContentLength(cl); err != nil || n > b.Config.MaxBodyBytes {
			deny(principal, envelope.Fail(ports.ErrBodyTooLarge, "", nil))
			return
		}
	}
	r = r.WithContext(withPrincipal(r.Context(), principal))
	b.Handler.ServeHTTP(w, r)
}

func parseContentLength(s string) (int64, error) {
	if len(s) > 12 {
		return 0, errInvalidCL
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, errInvalidCL
		}
	}
	var n int64
	for _, c := range s {
		n = n*10 + int64(c-'0')
	}
	return n, nil
}

var errInvalidCL = &ports.APIError{Code: ports.ErrUsage}

func writeEnvelope(w http.ResponseWriter, res envelope.Result, status int) {
	if status == 0 {
		status = envelope.HTTPStatus(res)
	}
	if res.IngressID != "" {
		w.Header().Set("X-ATO-Ingress-ID", res.IngressID)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(res)
}
