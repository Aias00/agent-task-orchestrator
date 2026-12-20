package telemetry

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func scrape(handler http.Handler) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	return rec
}

func sample(body, name string) string {
	for line := range strings.SplitSeq(body, "\n") {
		if value, ok := strings.CutPrefix(line, name+" "); ok {
			return value
		}
	}
	return ""
}

func TestPrometheusExposition(t *testing.T) {
	r := NewRegistry()
	r.started = time.Now().Add(-2 * time.Second)
	// Record multiple label tuples out of order to verify lexical sorting of
	// both families and label names/series while keeping numeric bucket order.
	r.RecordRequest("standalone", "list", http.StatusOK, -time.Second)
	r.RecordRequest("standalone", "list", http.StatusOK, 5*time.Millisecond)
	r.RecordRequest("standalone", "list", http.StatusForbidden, 6*time.Millisecond)
	r.RecordRequest("standalone", "list", http.StatusInternalServerError, 12*time.Second)
	r.RecordRequest("cluster", "health", http.StatusOK, 2*time.Millisecond)
	r.RecordAuthRejection("standalone", "FORBIDDEN")
	r.RecordAuthRejection("standalone", "FORBIDDEN")
	r.RecordAuthRejection("cluster", "AUTH_REQUIRED")

	rec := scrape(r.Handler())
	if rec.Code != http.StatusOK {
		t.Fatalf("scrape status = %d", rec.Code)
	}
	for key, want := range map[string]string{
		"Content-Type":           "text/plain; version=0.0.4; charset=utf-8",
		"Cache-Control":          "no-store",
		"X-Content-Type-Options": "nosniff",
	} {
		if got := rec.Header().Get(key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}

	const want = `# HELP ato_auth_rejections_total HTTP authentication and authorization rejections.
# TYPE ato_auth_rejections_total counter
ato_auth_rejections_total{code="AUTH_REQUIRED",role="cluster"} 1
ato_auth_rejections_total{code="FORBIDDEN",role="standalone"} 2
# HELP ato_http_request_duration_seconds HTTP request duration in seconds.
# TYPE ato_http_request_duration_seconds histogram
ato_http_request_duration_seconds_bucket{le="0.005",operation="health",role="cluster"} 1
ato_http_request_duration_seconds_bucket{le="0.01",operation="health",role="cluster"} 1
ato_http_request_duration_seconds_bucket{le="0.025",operation="health",role="cluster"} 1
ato_http_request_duration_seconds_bucket{le="0.05",operation="health",role="cluster"} 1
ato_http_request_duration_seconds_bucket{le="0.1",operation="health",role="cluster"} 1
ato_http_request_duration_seconds_bucket{le="0.25",operation="health",role="cluster"} 1
ato_http_request_duration_seconds_bucket{le="0.5",operation="health",role="cluster"} 1
ato_http_request_duration_seconds_bucket{le="1",operation="health",role="cluster"} 1
ato_http_request_duration_seconds_bucket{le="2.5",operation="health",role="cluster"} 1
ato_http_request_duration_seconds_bucket{le="5",operation="health",role="cluster"} 1
ato_http_request_duration_seconds_bucket{le="10",operation="health",role="cluster"} 1
ato_http_request_duration_seconds_bucket{le="+Inf",operation="health",role="cluster"} 1
ato_http_request_duration_seconds_sum{operation="health",role="cluster"} 0.002
ato_http_request_duration_seconds_count{operation="health",role="cluster"} 1
ato_http_request_duration_seconds_bucket{le="0.005",operation="list",role="standalone"} 2
ato_http_request_duration_seconds_bucket{le="0.01",operation="list",role="standalone"} 3
ato_http_request_duration_seconds_bucket{le="0.025",operation="list",role="standalone"} 3
ato_http_request_duration_seconds_bucket{le="0.05",operation="list",role="standalone"} 3
ato_http_request_duration_seconds_bucket{le="0.1",operation="list",role="standalone"} 3
ato_http_request_duration_seconds_bucket{le="0.25",operation="list",role="standalone"} 3
ato_http_request_duration_seconds_bucket{le="0.5",operation="list",role="standalone"} 3
ato_http_request_duration_seconds_bucket{le="1",operation="list",role="standalone"} 3
ato_http_request_duration_seconds_bucket{le="2.5",operation="list",role="standalone"} 3
ato_http_request_duration_seconds_bucket{le="5",operation="list",role="standalone"} 3
ato_http_request_duration_seconds_bucket{le="10",operation="list",role="standalone"} 3
ato_http_request_duration_seconds_bucket{le="+Inf",operation="list",role="standalone"} 4
ato_http_request_duration_seconds_sum{operation="list",role="standalone"} 12.011
ato_http_request_duration_seconds_count{operation="list",role="standalone"} 4
# HELP ato_http_requests_total Completed HTTP requests.
# TYPE ato_http_requests_total counter
ato_http_requests_total{operation="health",role="cluster",status_class="2xx"} 1
ato_http_requests_total{operation="list",role="standalone",status_class="2xx"} 2
ato_http_requests_total{operation="list",role="standalone",status_class="4xx"} 1
ato_http_requests_total{operation="list",role="standalone",status_class="5xx"} 1
# HELP ato_process_uptime_seconds Seconds since this process initialized telemetry.
# TYPE ato_process_uptime_seconds gauge
`
	body := rec.Body.String()
	prefix, uptime, ok := strings.Cut(body, "\nato_process_uptime_seconds ")
	if !ok || prefix+"\n" != want {
		t.Fatalf("unexpected Prometheus exposition:\n%s", body)
	}
	seconds, err := strconv.ParseFloat(strings.TrimSuffix(uptime, "\n"), 64)
	if !strings.HasSuffix(uptime, "\n") || err != nil || math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds < 2 {
		t.Fatalf("invalid uptime %q", uptime)
	}
}

func TestEmptyRegistry(t *testing.T) {
	body := scrape(NewRegistry().Handler()).Body.String()
	if strings.Contains(body, "{") || sample(body, "ato_process_uptime_seconds") == "" {
		t.Fatalf("unexpected samples from an empty registry:\n%s", body)
	}
}

func TestMetricLabels(t *testing.T) {
	if got, want := quoteLabel("role\\\"\nend"), `"role\\\"\nend"`; got != want {
		t.Fatalf("quoteLabel = %q, want %q", got, want)
	}

	r := NewRegistry()
	for _, bad := range []string{"", "raw\"\\\r\nlabel", "/list?secret=fixture", "café", strings.Repeat("a", 65)} {
		r.RecordRequest(bad, "task_list-v2", 0, time.Millisecond)
		r.RecordAuthRejection("node", bad)
	}
	r.RecordRequest("cluster", "list", 100, time.Millisecond)
	r.RecordRequest("cluster", "list", 399, time.Millisecond)
	body := scrape(r.Handler()).Body.String()
	for name, want := range map[string]string{
		`ato_http_requests_total{operation="task_list-v2",role="other",status_class="other"}`: "5",
		`ato_auth_rejections_total{code="other",role="node"}`:                                 "5",
		`ato_http_requests_total{operation="list",role="cluster",status_class="1xx"}`:         "1",
		`ato_http_requests_total{operation="list",role="cluster",status_class="3xx"}`:         "1",
	} {
		if got := sample(body, name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if strings.Count(body, "ato_http_requests_total{") != 3 || strings.Count(body, "ato_auth_rejections_total{") != 1 {
		t.Fatalf("unexpected series after sanitization:\n%s", body)
	}
}

func TestCardinalityCap(t *testing.T) {
	r := NewRegistry()
	r.RecordAuthRejection("", "")
	for i := range maxLabelPairs + 10 {
		key := fmt.Sprintf("value_%d", i)
		r.RecordRequest("standalone", key, http.StatusOK, time.Millisecond)
		r.RecordAuthRejection("standalone", key)
	}
	r.RecordRequest("standalone", "value_0", http.StatusOK, time.Millisecond)
	r.RecordRequest("standalone", "value_0", http.StatusForbidden, time.Millisecond)
	r.RecordRequest("standalone", "value_127", http.StatusForbidden, time.Millisecond)
	r.RecordAuthRejection("standalone", "value_0")

	body := scrape(r.Handler()).Body.String()
	for family, count := range map[string]int{
		"ato_http_requests_total{":                 maxLabelPairs + 2,
		"ato_http_request_duration_seconds_count{": maxLabelPairs,
		"ato_auth_rejections_total{":               maxLabelPairs,
	} {
		if got := strings.Count(body, family); got != count {
			t.Errorf("%s has %d series, want %d", family, got, count)
		}
	}
	for name, want := range map[string]string{
		`ato_http_requests_total{operation="value_0",role="standalone",status_class="2xx"}`: "2",
		`ato_http_requests_total{operation="value_0",role="standalone",status_class="4xx"}`: "1",
		`ato_http_requests_total{operation="other",role="other",status_class="2xx"}`:        "11",
		`ato_http_requests_total{operation="other",role="other",status_class="4xx"}`:        "1",
		`ato_http_request_duration_seconds_count{operation="other",role="other"}`:           "12",
		`ato_auth_rejections_total{code="value_0",role="standalone"}`:                       "2",
		`ato_auth_rejections_total{code="other",role="other"}`:                              "12",
	} {
		if got := sample(body, name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
}

func TestConcurrentRecordingAndScraping(t *testing.T) {
	const (
		writers  = 8
		writes   = 100
		labels   = `operation="rpc",role="node"`
		requests = "ato_http_requests_total{" + labels + `,status_class="4xx"}`
		count    = "ato_http_request_duration_seconds_count{" + labels + "}"
		bucket   = `ato_http_request_duration_seconds_bucket{le="+Inf",` + labels + "}"
		auth     = `ato_auth_rejections_total{code="AUTH_REQUIRED",role="node"}`
	)
	r := NewRegistry()
	handler := r.Handler()
	r.RecordRequest("node", "rpc", http.StatusUnauthorized, time.Millisecond)

	start := make(chan struct{})
	var wg sync.WaitGroup
	for range writers {
		wg.Go(func() {
			<-start
			for range writes {
				r.RecordRequest("node", "rpc", http.StatusUnauthorized, time.Millisecond)
				r.RecordAuthRejection("node", "AUTH_REQUIRED")
			}
		})
	}
	for range 4 {
		wg.Go(func() {
			<-start
			for range 40 {
				body := scrape(handler).Body.String()
				n := sample(body, requests)
				if n == "" || sample(body, count) != n || sample(body, bucket) != n {
					t.Errorf("inconsistent request snapshot:\n%s", body)
					return
				}
			}
		})
	}
	close(start)
	wg.Wait()

	body := scrape(handler).Body.String()
	if got, want := sample(body, requests), strconv.Itoa(writers*writes+1); got != want {
		t.Errorf("recorded requests = %q, want %s", got, want)
	}
	if got, want := sample(body, auth), strconv.Itoa(writers*writes); got != want {
		t.Errorf("auth rejections = %q, want %s", got, want)
	}
}

func TestAccessLog(t *testing.T) {
	var out bytes.Buffer
	log := NewLoggerWithConfig(&out, LoggerConfig{
		AllowedPrincipals: map[string]bool{"alice": true},
		ProtectedValues:   []string{"token-fixture", "cookie-fixture", "query-fixture", "body-fixture", "OPSECRET"},
	})
	req := httptest.NewRequest(http.MethodPost, "/tasks?secret=query-fixture", strings.NewReader("body-fixture"))
	req.Header.Set("Authorization", "Bearer token-fixture")
	req.AddCookie(&http.Cookie{Name: "session", Value: "cookie-fixture"})

	event := AccessEvent{
		At:   time.Date(2026, 12, 1, 8, 2, 3, 456789123, time.FixedZone("test", 3600)),
		Role: "standalone", Method: req.Method, Operation: "submit",
		Status: http.StatusForbidden, LatencyMS: 1.125, Principal: "alice",
		IngressID: "ingress-a8bb90ad4f59433985f510fcb53b645e", ErrorCode: "FORBIDDEN",
	}
	if err := log.Log(event); err != nil {
		t.Fatal(err)
	}
	const want = `{"at":"2026-12-01T07:02:03.456789123Z","role":"standalone","method":"POST","operation":"submit","status":403,"latency_ms":1.125,"principal":"alice","ingress_id":"ingress-a8bb90ad4f59433985f510fcb53b645e","error_code":"FORBIDDEN"}`
	if got := out.String(); got != want+"\n" {
		t.Fatalf("access log = %q, want %q followed by a newline", got, want)
	}

	// Verify both raw header/URI payloads AND bare identifier-shaped secrets never leak into any field.
	bareSecrets := []string{"token-fixture", "cookie-fixture", "query-fixture", "body-fixture", "OPSECRET"}
	for _, secret := range bareSecrets {
		out.Reset()
		if err := log.Log(AccessEvent{
			Role: secret, Method: secret, Operation: secret,
			Principal: secret, IngressID: secret, ErrorCode: secret,
		}); err != nil {
			t.Fatal(err)
		}
		raw := out.String()
		if strings.Contains(raw, secret) {
			t.Fatalf("bare secret %q leaked into access log: %s", secret, raw)
		}
		var got AccessEvent
		if err := json.Unmarshal([]byte(raw), &got); err != nil {
			t.Fatal(err)
		}
		if got.Role != "other" || got.Method != "other" || got.Operation != "other" ||
			got.Principal != "" || got.IngressID != "" || got.ErrorCode != "" {
			t.Fatalf("unexpected non-empty metadata for bare secret %q: %+v", secret, got)
		}
	}

	out.Reset()
	if err := log.Log(AccessEvent{
		Role: "raw\nrole", Method: req.Header.Get("Authorization"), Operation: req.URL.RequestURI(),
		Principal: req.Header.Get("Cookie"), ErrorCode: "raw\r\nerror", IngressID: "{\"body\":\"body-fixture\"}",
	}); err != nil {
		t.Fatal(err)
	}
	var got AccessEvent
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.At.IsZero() || got.At.Location() != time.UTC {
		t.Errorf("default timestamp = %s", got.At)
	}
	if got.Role != "other" || got.Method != "other" || got.Operation != "other" ||
		got.Principal != "" || got.ErrorCode != "" || got.IngressID != "" || strings.Count(out.String(), "\n") != 1 {
		t.Errorf("unexpected access log for invalid metadata: %s", &out)
	}
}

func TestConcurrentAccessLogging(t *testing.T) {
	const writers = 12
	const writes = 50
	var out bytes.Buffer
	log := NewLoggerWithConfig(&out, LoggerConfig{})
	var wg sync.WaitGroup
	for worker := range writers {
		wg.Go(func() {
			for i := range writes {
				id := fmt.Sprintf("ingress-%016x%016x", worker, i)
				if err := log.Log(AccessEvent{IngressID: id, Principal: "@local"}); err != nil {
					t.Errorf("log: %v", err)
					return
				}
			}
		})
	}
	wg.Wait()

	seen := make(map[string]bool)
	for line := range strings.SplitSeq(strings.TrimSuffix(out.String(), "\n"), "\n") {
		var event AccessEvent
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatalf("invalid JSON line: %v", err)
		}
		if seen[event.IngressID] || event.IngressID == "" || event.Principal != "@local" {
			t.Fatalf("invalid access event: %+v", event)
		}
		seen[event.IngressID] = true
	}
	if got := len(seen); got != writers*writes {
		t.Fatalf("logged %d lines, want %d", got, writers*writes)
	}
}

type shortWriter struct{}

func (shortWriter) Write([]byte) (int, error) { return 0, nil }

func TestAccessLogWriteErrors(t *testing.T) {
	if err := NewLoggerWithConfig(shortWriter{}, LoggerConfig{}).Log(AccessEvent{}); !errors.Is(err, io.ErrShortWrite) {
		t.Errorf("short write returned %v, want %v", err, io.ErrShortWrite)
	}
	reader, writer := io.Pipe()
	_ = reader.Close()
	defer writer.Close()
	if err := NewLoggerWithConfig(writer, LoggerConfig{}).Log(AccessEvent{}); !errors.Is(err, io.ErrClosedPipe) {
		t.Errorf("closed writer returned %v, want %v", err, io.ErrClosedPipe)
	}
	var out bytes.Buffer
	if err := NewLoggerWithConfig(&out, LoggerConfig{}).Log(AccessEvent{LatencyMS: math.NaN()}); err == nil || out.Len() != 0 {
		t.Errorf("invalid JSON value produced error %v and wrote %d bytes", err, out.Len())
	}
}
