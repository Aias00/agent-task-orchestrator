package integrationtests

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/provider"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

func TestReviewWorkerProbeDiagnostic(t *testing.T) {
	for _, mode := range []string{"adapter-probe", "untrusted-next-step", "redact-and-bound"} {
		t.Run(mode, func(t *testing.T) {
			r := newReviewRegression(t, nil, nil)
			const secret = "fixture-private-value"
			exe := filepath.Join(r.root, "synthetic-codex")
			code := ports.ErrProviderProbeFailed
			want := ""
			if mode == "adapter-probe" {
				must(t, os.WriteFile(exe, []byte("#!/bin/sh\nexit 1\n"), 0700))
				a := provider.Adapter{Exec: fixtureExec(func(_ context.Context, req ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
					if req.Role != ports.ProcessProbe {
						t.Fatal("unexpected launch")
					}
					res := fixtureCodexBatchHelp()
					res.Stdout = []byte("Usage: codex exec [OPTIONS] --sandbox --json --output-last-message " + exe + " " + secret)
					res.Stderr = []byte("raw fixture stderr " + secret)
					return res, nil
				}), Config: provider.Config{Env: []string{"PATH=/usr/bin:/bin", "HOME=" + r.root, "ATO_CODEX_BIN=" + exe}}}
				fixtureExecutorFields(r.engine).Workers[ports.ProviderCodex] = a
				want = "--output-schema"
			} else {
				r.onWorker = func(ports.WorkerRequest) ports.WorkerResult {
					out := ports.WorkerResult{Status: ports.WorkerBlocked, FailureCode: &code,
						NextStep: "untrusted worker text " + exe + " " + secret}
					if mode == "redact-and-bound" {
						out.PreExecutionDiagnostic = "Public guidance " + secret + " " + strings.Repeat("x", 2100) + "trailing sentinel"
					}
					return out
				}
				*fixtureExecutorFields(r.engine).Redact = func(text string) string { return strings.ReplaceAll(text, secret, "[redacted]") }
				if mode == "redact-and-bound" {
					want = "Public guidance [redacted]"
				}
			}
			r.run(t, "blocked", code)
			db := openSQLite(t, r.path)
			defer db.Close()
			var next, rawEvidence string
			must(t, db.QueryRowContext(r.ctx, "SELECT next_step FROM tasks WHERE id=?", taskOne).Scan(&next))
			must(t, db.QueryRowContext(r.ctx, "SELECT detail_json FROM events WHERE task_id=? AND kind='worker_failure_evidence'", taskOne).Scan(&rawEvidence))
			evidence := decode[struct {
				Detail string
			}](t, []byte(rawEvidence))
			status := r.gw.Call(r.ctx, auth.LocalCaller(), ports.OpStatus, map[string]any{"task_id": string(taskOne)})
			requireReply(t, status, "")
			projected := decode[struct {
				Next string `json:"next_step"`
			}](t, status.Data).Next
			if want == "" {
				if evidence.Detail != "" || next != "Inspect the worker dispatch and failure evidence." {
					t.Fatalf("unstructured worker guidance was retained: next=%q detail=%q", next, evidence.Detail)
				}
			} else if !strings.Contains(next, want) || next != evidence.Detail || !strings.Contains(projected, want) {
				t.Fatalf("public diagnostic missing from next step, evidence or status: next=%q detail=%q status=%q", next, evidence.Detail, projected)
			}
			for _, private := range []string{secret, exe, "raw fixture stderr", "untrusted worker text", "trailing sentinel"} {
				if strings.Contains(next+rawEvidence+string(status.Data), private) {
					t.Error("private or oversized content reached public diagnostics")
				}
			}
			if len(evidence.Detail) > 2000 || len(next) > 2000 {
				t.Error("public diagnostic exceeded the byte limit")
			}
		})
	}
}
