package postgres

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestNodeCapabilityProtocolMatrix(t *testing.T) {
	for _, tc := range []struct {
		name  string
		raw   string
		slots int
		fresh bool
		ready bool
		code  ports.ErrorCode
		diag  int
	}{
		{"historical protocol 1", `{"protocol":1,"workers":{"codex":true},"codex_app_server":{"declared":true,"installed":true,"provider_verified":null}}`, 1, true, false, ports.ErrUnsupportedVersion, 1},
		{"missing protocol advertisement", `{}`, 1, true, false, ports.ErrUnsupportedVersion, 0},
		{"current Go writer", `{"protocol":2,"ato_runtime_ready":true}`, 1, true, true, "", 0},
		{"future protocol", `{"protocol":3,"ato_capability_witness_v1":{"Witnesses":"future"}}`, 1, true, false, ports.ErrUnsupportedVersion, 0},
		{"unknown capacity", `{"protocol":2,"ato_runtime_ready":true}`, 0, true, false, ports.ErrNodeUnavailable, 0},
		{"offline", `{"protocol":2,"ato_runtime_ready":true}`, 1, false, false, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at := time.Unix(100, 0).UTC()
			o := ports.NodeObservation{Binding: ports.NodeBinding{Cluster: "c", Node: "n", Instance: "i"},
				Capacity: tc.slots, Current: tc.fresh, Reservations: 1, ObservedAt: &at}
			if err := applyNodeCapabilities(&o, json.RawMessage(tc.raw)); err != nil {
				t.Fatal(err)
			}
			var code ports.ErrorCode
			if o.Error != nil {
				code = *o.Error
			}
			if o.Ready != tc.ready || code != tc.code || o.Reservations != 1 ||
				len(o.Capabilities.Diagnostics) != tc.diag || len(o.Capabilities.Witnesses) != 0 {
				t.Fatalf("unexpected observation: %#v", o)
			}
			if tc.diag > 0 && o.Capabilities.Diagnostics[0].Available != nil {
				t.Fatal("legacy installation was promoted to availability")
			}
		})
	}
}
