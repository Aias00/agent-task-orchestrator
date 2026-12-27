package provider

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestRuntimeReviewAdapterKeepsFieldDetailAndSession(t *testing.T) {
	for _, kind := range []ports.ProviderKind{ports.ProviderCodex, ports.ProviderClaude, ports.ProviderAGY} {
		for _, malformed := range []bool{false, true} {
			name := string(kind) + "/valid_envelope"
			if malformed {
				name = string(kind) + "/malformed"
			}
			t.Run(name, func(t *testing.T) {
				const secret = "synthetic-private-fixture"
				doc := json.RawMessage(`{"verdict":"approve","summary":"fixture","findings":[{"id":"F1","severity":"major","category":"correctness","file":"app.py","lines":"1-2","title":"fixture","evidence":"fixture","required_fix":"fix"}],"checked_items":[],"residual_risks":[]}`)
				req := ports.ReviewRequest{Agent: ports.AgentSelection{Kind: kind}, Worktree: t.TempDir(),
					RuntimeDir: filepath.Join(t.TempDir(), "review"), Prompt: "Review fixture", SessionMode: "fresh_only"}
				encode := func(m map[string]any) string {
					if malformed {
						return "{" + secret
					}
					return string(jsonData(m))
				}
				stdout := encode(map[string]any{"status": "SUCCESS", "conversation_id": "fixture-session", "structured_output": doc})
				if kind == ports.ProviderClaude {
					stdout = encode(map[string]any{"type": "result", "structured_output": doc})
				}
				a, _ := batchAdapter(t, kind, stdout, "", 0)
				a.Config.Env = append(a.Config.Env, "TEST_API_KEY="+secret)
				if kind == ports.ProviderCodex {
					a.Exec = recordedExec{run: func(_ context.Context, cmd ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
						i := slices.Index(cmd.Argv, "-o")
						payload := doc
						if malformed {
							payload = []byte("{")
						}
						if err := os.WriteFile(cmd.Argv[i+1], payload, 0600); err != nil {
							t.Fatal(err)
						}
						exit := 0
						return ports.ProcessResult{Code: ok, ExitCode: &exit, Cleanup: ports.ProcessExited, Stdout: []byte(`{"type":"thread.started","thread_id":"fixture-session"}`)}, nil
					}}
				}
				result, err := a.RunReview(t.Context(), req)
				if err != nil || result.Code != badProtocol || result.Detail == "" || strings.Contains(result.Detail, secret) {
					t.Fatalf("bad review failure: %+v %v", result, err)
				}
				if !malformed && (result.SessionID == nil || *result.SessionID == "" || !strings.Contains(result.Detail, "findings[0].lines")) {
					t.Fatalf("validation lost field or session: %+v", result)
				}
			})
		}
	}
}

type runtimePeerDelivery struct {
	steerFixture
	calls int
}

func (d *runtimePeerDelivery) Offer(ctx context.Context, run ports.RunBinding, turn ports.NativeTurn) (*ports.LiveInputOffer, error) {
	d.calls++
	if d.calls > 1 {
		return nil, nil
	}
	return d.steerFixture.Offer(ctx, run, turn)
}

func TestRuntimeAppServerSyntheticPeer(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal("Node.js is required to drive the synthetic app-server peer")
	}
	fixture, err := filepath.Abs("../../../testdata/fixtures/codex_native_rpc.cjs")
	if err != nil {
		t.Fatal(err)
	}
	script, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		mode      string
		execution string
		delivery  ports.EffectState
		terminal  bool
	}{
		{"steer", "", ports.EffectApplied, true}, {"late", "", "", true}, {"reject", "", ports.EffectRejected, true},
		{"ack_unknown", "unknown", ports.EffectUnknown, true}, {"unsafe", "none", "", false}, {"unsupported", "none", "", false},
		{"disconnect", "unknown", "", false}, {"interrupt", "", "", true}, {"interrupt_unknown", "unknown", "", false},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			req := workerRequest(t, ports.ProviderCodex, ports.WorkerAppServer)
			req.Worktree, err = filepath.EvalSymlinks(req.Worktree)
			if err != nil {
				t.Fatal(err)
			}
			off := false
			req.Sandbox.NetworkAccess = &off
			binary := filepath.Join(t.TempDir(), "fixture-codex")
			if err := os.WriteFile(binary, append([]byte("#!"+node+"\nif (process.argv.includes('--help')) { console.log('Usage: codex app-server [OPTIONS] --listen stdio://'); process.exit(0); }\n"), script...), 0700); err != nil {
				t.Fatal(err)
			}
			home := t.TempDir()
			inspector := platform.Inspector{}
			a := Adapter{Exec: platform.Executor{}, Inspector: inspector, Config: Config{Env: []string{"HOME=" + home, "PATH=/usr/bin:/bin",
				"CODEX_HOME=" + home, "ATO_FIXTURE_NATIVE_MODE=" + tc.mode}, Executables: map[ports.ProviderKind]string{ports.ProviderCodex: binary}, CodexHome: home}}
			records := []ports.InputRecord{{ID: "input-0123456789abcdef0123456789abcdef", TaskID: req.Dispatch.Run.Task.ID,
				Revision: 1, Text: "Synthetic appended material", Actor: "fixture", Origin: ports.OriginCLI}}
			payload, err := inputPrompt(records)
			if err != nil {
				t.Fatal(err)
			}
			delivery := &runtimePeerDelivery{steerFixture: steerFixture{offer: ports.LiveInputOffer{
				Run: req.Dispatch.Run, Native: ports.NativeTurn{ThreadID: "fixture-thread", TurnID: "fixture-turn"}, Records: records, Through: 1, PayloadSHA: contract.SHA256([]byte(payload)),
			}}}
			req.LiveInput = delivery
			var events []string
			var samples []ports.UsageSample
			var group ports.ProcessGroup
			req.Hooks.Exec.Started = func(g ports.ProcessGroup) error { group = g; return nil }
			req.Hooks.Exec.Stop = func(context.Context) (bool, error) {
				return strings.HasPrefix(tc.mode, "interrupt") && slices.Contains(events, "native_turn_started"), nil
			}
			req.Hooks.Event = func(_ context.Context, event ports.ProviderEvent) error {
				events = append(events, event.Kind)
				return nil
			}
			req.Hooks.Usage = func(_ context.Context, sample ports.UsageSample) error { samples = append(samples, sample); return nil }
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			result, err := a.RunWorker(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			if slices.Contains(events, "native_turn_terminal") != tc.terminal {
				t.Fatalf("events=%v result=%+v", events, result)
			}
			if tc.delivery != "" {
				if len(delivery.settled) != 1 || delivery.settled[0].State != tc.delivery || delivery.calls != 1 {
					t.Fatalf("delivery receipts: %+v, offers=%d", delivery.settled, delivery.calls)
				}
			} else if delivery.calls != 0 || len(delivery.settled) != 0 {
				t.Fatal("unqualified or already-terminal turn offered input")
			}
			if tc.execution != "" {
				var meta struct{ Failure struct{ Execution string } }
				if err := json.Unmarshal(result.Metadata, &meta); err != nil || meta.Failure.Execution != tc.execution {
					t.Fatalf("failure=%s, result=%+v", result.Metadata, result)
				}
			} else if tc.mode == "interrupt" {
				if result.Blocker != "STOPPED" {
					t.Fatalf("interrupt result: %+v", result)
				}
			} else if result.Status != ports.WorkerCompleted {
				t.Fatalf("terminal result: %+v", result)
			}
			if tc.mode == "steer" {
				if len(samples) != 2 || string(samples[0].Detail) != string(samples[1].Detail) || samples[0].Input == nil || *samples[0].Input != 4 {
					t.Fatalf("duplicate cumulative usage changed its identity or counters: %+v", samples)
				}
			}
			if group.Leader.PID < 2 {
				t.Fatal("fixture process never registered")
			}
			obs, err := inspector.Inspect(ctx, group.Leader)
			if err != nil || obs.Disposition != ports.ProcessAbsent && obs.Disposition != ports.ProcessOther {
				t.Fatalf("peer survived cleanup: %+v %v", obs, err)
			}
		})
	}
}
