package auth

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestBoundaryUsesParsedContentLength(t *testing.T) {
	const token = "synthetic-fixture-token"
	for _, tc := range []struct {
		name   string
		limit  int64
		length int64
		status int
	}{
		{"unlimited", 0, 4, http.StatusNoContent},
		{"at limit", 4, 4, http.StatusNoContent},
		{"too large", 3, 4, http.StatusRequestEntityTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "http://fixture.invalid/", strings.NewReader("body"))
			r.Header.Set("Authorization", "Bearer "+token)
			r.Header.Set("Content-Length", "4")
			w := httptest.NewRecorder()
			b := Boundary{
				Config: Config{
					AllowedHosts: map[string]bool{"fixture.invalid": true},
					Principals:   map[ports.PrincipalID]Principal{"fixture": {Name: "fixture", Token: token}},
					MaxBodyBytes: tc.limit,
				},
				Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.ContentLength != tc.length {
						t.Fatalf("parsed content length = %d, want %d", r.ContentLength, tc.length)
					}
					w.WriteHeader(http.StatusNoContent)
				}),
			}
			b.ServeHTTP(w, r)
			if w.Code != tc.status {
				t.Fatalf("status = %d, want %d", w.Code, tc.status)
			}
		})
	}
}
