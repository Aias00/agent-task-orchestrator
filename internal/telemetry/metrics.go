// Package telemetry collects HTTP metrics and writes structured access events.
package telemetry

import (
	"bytes"
	"cmp"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	other         = "other"
	maxLabelPairs = 128 // Includes one slot for overflow.
)

var durationBounds = [...]time.Duration{
	5 * time.Millisecond,
	10 * time.Millisecond,
	25 * time.Millisecond,
	50 * time.Millisecond,
	100 * time.Millisecond,
	250 * time.Millisecond,
	500 * time.Millisecond,
	time.Second,
	2500 * time.Millisecond,
	5 * time.Second,
	10 * time.Second,
}

var statusClasses = [...]string{"1xx", "2xx", "3xx", "4xx", "5xx", other}

type labelPair struct {
	role  string
	value string
}

var overflowLabels = labelPair{other, other}

type requestStats struct {
	byStatus [len(statusClasses)]uint64
	buckets  [len(durationBounds)]uint64
	count    uint64
	sum      float64
}

// Registry records metrics for one process. Create it with NewRegistry.
type Registry struct {
	started    time.Time
	mu         sync.Mutex
	requests   map[labelPair]requestStats
	rejections map[labelPair]uint64
}

// NewRegistry starts a registry with no observations.
func NewRegistry() *Registry {
	return &Registry{
		started:    time.Now(),
		requests:   map[labelPair]requestStats{overflowLabels: {}},
		rejections: map[labelPair]uint64{overflowLabels: 0},
	}
}

// RecordRequest counts one response and observes its duration. Role and
// operation are application classifications such as "standalone" and "list".
func (r *Registry) RecordRequest(role, operation string, status int, duration time.Duration) {
	labels := labelPair{metricLabel(role), metricLabel(operation)}
	class := len(statusClasses) - 1
	if status >= 100 && status <= 599 {
		class = status/100 - 1
	}
	duration = max(0, duration)

	r.mu.Lock()
	labels = boundedKey(r.requests, labels)
	stats := r.requests[labels]
	stats.byStatus[class]++
	stats.count++
	stats.sum += duration.Seconds()
	for i, bound := range durationBounds {
		if duration <= bound {
			stats.buckets[i]++
			break
		}
	}
	r.requests[labels] = stats
	r.mu.Unlock()
}

// RecordAuthRejection counts a rejection by service role and application code.
func (r *Registry) RecordAuthRejection(role, code string) {
	labels := labelPair{metricLabel(role), metricLabel(code)}
	r.mu.Lock()
	r.rejections[boundedKey(r.rejections, labels)]++
	r.mu.Unlock()
}

func boundedKey[V any](series map[labelPair]V, labels labelPair) labelPair {
	if _, exists := series[labels]; !exists && len(series) >= maxLabelPairs {
		return overflowLabels
	}
	return labels
}

func metricLabel(value string) string {
	if value = safeIdentifier(value); value != "" {
		return value
	}
	return other
}

// safeIdentifier accepts short ASCII identifiers used for telemetry metadata.
func safeIdentifier(value string) string {
	if len(value) > 64 {
		return ""
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9':
		case i > 0 && (c == '_' || c == '-'):
		default:
			return ""
		}
	}
	return value
}

var labelEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

func quoteLabel(value string) string {
	return `"` + labelEscaper.Replace(value) + `"`
}

func sortedKeys[V any](series map[labelPair]V) []labelPair {
	return slices.SortedFunc(maps.Keys(series), func(a, b labelPair) int {
		return cmp.Or(cmp.Compare(a.value, b.value), cmp.Compare(a.role, b.role))
	})
}

// Handler serves Prometheus text metrics in deterministic lexical family and
// label-name order. Mount it behind authentication.
func (r *Registry) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		r.mu.Lock()
		requests := maps.Clone(r.requests)
		rejections := maps.Clone(r.rejections)
		uptime := time.Since(r.started).Seconds()
		r.mu.Unlock()

		var out bytes.Buffer
		requestKeys := sortedKeys(requests)

		fmt.Fprintln(&out, "# HELP ato_auth_rejections_total HTTP authentication and authorization rejections.")
		fmt.Fprintln(&out, "# TYPE ato_auth_rejections_total counter")
		for _, labels := range sortedKeys(rejections) {
			if count := rejections[labels]; count != 0 {
				fmt.Fprintf(&out, "ato_auth_rejections_total{code=%s,role=%s} %d\n",
					quoteLabel(labels.value), quoteLabel(labels.role), count)
			}
		}

		fmt.Fprintln(&out, "# HELP ato_http_request_duration_seconds HTTP request duration in seconds.")
		fmt.Fprintln(&out, "# TYPE ato_http_request_duration_seconds histogram")
		for _, labels := range requestKeys {
			stats := requests[labels]
			if stats.count == 0 {
				continue
			}
			base := "operation=" + quoteLabel(labels.value) + ",role=" + quoteLabel(labels.role)
			var cumulative uint64
			for i, bound := range durationBounds {
				cumulative += stats.buckets[i]
				fmt.Fprintf(&out, "ato_http_request_duration_seconds_bucket{le=\"%g\",%s} %d\n",
					bound.Seconds(), base, cumulative)
			}
			fmt.Fprintf(&out, "ato_http_request_duration_seconds_bucket{le=\"+Inf\",%s} %d\n", base, stats.count)
			fmt.Fprintf(&out, "ato_http_request_duration_seconds_sum{%s} %g\n", base, stats.sum)
			fmt.Fprintf(&out, "ato_http_request_duration_seconds_count{%s} %d\n", base, stats.count)
		}

		fmt.Fprintln(&out, "# HELP ato_http_requests_total Completed HTTP requests.")
		fmt.Fprintln(&out, "# TYPE ato_http_requests_total counter")
		for _, labels := range requestKeys {
			stats := requests[labels]
			for i, count := range stats.byStatus {
				if count != 0 {
					fmt.Fprintf(&out, "ato_http_requests_total{operation=%s,role=%s,status_class=%s} %d\n",
						quoteLabel(labels.value), quoteLabel(labels.role), quoteLabel(statusClasses[i]), count)
				}
			}
		}

		fmt.Fprintln(&out, "# HELP ato_process_uptime_seconds Seconds since this process initialized telemetry.")
		fmt.Fprintln(&out, "# TYPE ato_process_uptime_seconds gauge")
		fmt.Fprintf(&out, "ato_process_uptime_seconds %g\n", uptime)

		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		_, _ = w.Write(out.Bytes())
	})
}
