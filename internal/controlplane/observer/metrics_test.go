package observer

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestObservedMetricsGapsAndHistoricBaseline(t *testing.T) {
	prior := readSampleDetail(&ports.WatchdogSample{Detail: json.RawMessage(`{
		"observer_started_at":100,"interval_seconds":10,"status":"waiting_input",
		"execution":"active","observed_active_seconds":5,"observed_wait_seconds":2
	}`)})
	for _, tc := range []struct {
		name              string
		started, interval float64
		delta             time.Duration
		active, waiting   float64
	}{
		{"adjacent", 100, 10, 10 * time.Second, 15, 12},
		{"restart", 110, 10, 10 * time.Second, 5, 2},
		{"interval change", 100, 20, 10 * time.Second, 5, 2},
		{"missed samples", 100, 10, 21 * time.Second, 5, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := prior
			d.ObserverStarted, d.Interval = tc.started, tc.interval
			accumulateObserved(&d, prior, tc.delta, time.Duration(tc.interval)*time.Second, true)
			if *d.ActiveTime != tc.active || *d.WaitTime != tc.waiting {
				t.Fatalf("got active/wait %v/%v, want %v/%v", *d.ActiveTime, *d.WaitTime, tc.active, tc.waiting)
			}
		})
	}
	if addObserved(nil, 10) != nil {
		t.Fatal("an absent historical baseline became a numeric duration")
	}
}
