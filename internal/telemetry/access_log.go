package telemetry

import (
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"strings"
	"sync"
	"time"
)

// AccessEvent contains only classified HTTP metadata. Supply the service role,
// an application operation name, a resolved principal name, a server-generated
// ingress ID, and an application error code. Never pass credentials, headers,
// cookies, URLs, query parameters, or body content as metadata.
type AccessEvent struct {
	At        time.Time `json:"at"`
	Role      string    `json:"role"`
	Method    string    `json:"method"`
	Operation string    `json:"operation"`
	Status    int       `json:"status"`
	LatencyMS float64   `json:"latency_ms"`
	Principal string    `json:"principal"`
	IngressID string    `json:"ingress_id"`
	ErrorCode string    `json:"error_code"`
}

// LoggerConfig restricts access-log metadata to trusted application values and
// prevents known credential values from appearing in emitted JSON lines.
type LoggerConfig struct {
	AllowedPrincipals map[string]bool
	ProtectedValues   []string
}

// Logger serializes complete JSON lines to its writer. Share one Logger among
// producers using the same writer.
type Logger struct {
	mu                sync.Mutex
	w                 io.Writer
	allowedPrincipals map[string]bool
	protectedValues   map[string]bool
}

// NewLogger creates an access logger writing to w with default strict field
// validation (only "@local" is emitted as Principal unless AllowedPrincipals
// is configured via NewLoggerWithConfig).
func NewLogger(w io.Writer) *Logger {
	return NewLoggerWithConfig(w, LoggerConfig{})
}

// NewLoggerWithConfig creates an access logger constrained to configured
// principals and protected secret values.
func NewLoggerWithConfig(w io.Writer, cfg LoggerConfig) *Logger {
	var allowed map[string]bool
	if len(cfg.AllowedPrincipals) != 0 {
		allowed = maps.Clone(cfg.AllowedPrincipals)
	}
	var protected map[string]bool
	if len(cfg.ProtectedValues) != 0 {
		protected = make(map[string]bool, len(cfg.ProtectedValues))
		for _, v := range cfg.ProtectedValues {
			if v != "" {
				protected[v] = true
			}
		}
	}
	return &Logger{
		w:                 w,
		allowedPrincipals: allowed,
		protectedValues:   protected,
	}
}

// Log writes one access event. A zero timestamp defaults to the time of logging.
func (l *Logger) Log(event AccessEvent) error {
	if event.At.IsZero() {
		event.At = time.Now()
	}
	event.At = event.At.UTC()
	event.Role = safeRole(event.Role)
	event.Method = safeMethod(event.Method)
	event.Operation = l.safeOperation(event.Operation)
	event.Principal = l.safePrincipal(event.Principal)
	event.IngressID = l.safeIngressID(event.IngressID)
	event.ErrorCode = l.safeErrorCode(event.ErrorCode)

	line, err := json.Marshal(event)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	l.mu.Lock()
	defer l.mu.Unlock()
	n, err := l.w.Write(line)
	if err == nil && n != len(line) {
		return io.ErrShortWrite
	}
	return err
}

func (l *Logger) isProtected(value string) bool {
	return value != "" && l.protectedValues != nil && l.protectedValues[value]
}

func safeRole(role string) string {
	switch role {
	case "standalone", "cluster", "node", "webhook", "automation":
		return role
	default:
		return other
	}
}

func (l *Logger) safeOperation(op string) string {
	if len(op) == 0 || len(op) > 64 || l.isProtected(op) {
		return other
	}
	for i := 0; i < len(op); i++ {
		c := op[i]
		switch {
		case 'a' <= c && c <= 'z':
		case i > 0 && ('0' <= c && c <= '9' || c == '_'):
		default:
			return other
		}
	}
	return op
}

func (l *Logger) safePrincipal(principal string) string {
	if principal == "" || len(principal) > 64 || l.isProtected(principal) {
		return ""
	}
	if principal == "@local" {
		return principal
	}
	if l.allowedPrincipals != nil && l.allowedPrincipals[principal] {
		for i := 0; i < len(principal); i++ {
			if principal[i] < 0x21 || principal[i] > 0x7e {
				return ""
			}
		}
		return principal
	}
	return ""
}

func (l *Logger) safeIngressID(id string) string {
	if l.isProtected(id) {
		return ""
	}
	hexPart, ok := strings.CutPrefix(id, "ingress-")
	if !ok || len(hexPart) != 32 {
		return ""
	}
	for i := 0; i < len(hexPart); i++ {
		c := hexPart[i]
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f') {
			return ""
		}
	}
	return id
}

func (l *Logger) safeErrorCode(code string) string {
	if len(code) == 0 || len(code) > 64 || l.isProtected(code) {
		return ""
	}
	for i := 0; i < len(code); i++ {
		c := code[i]
		switch {
		case 'A' <= c && c <= 'Z':
		case i > 0 && ('0' <= c && c <= '9' || c == '_'):
		default:
			return ""
		}
	}
	return code
}

func safeMethod(method string) string {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut,
		http.MethodPatch, http.MethodDelete, http.MethodConnect, http.MethodOptions, http.MethodTrace:
		return method
	default:
		return other
	}
}
