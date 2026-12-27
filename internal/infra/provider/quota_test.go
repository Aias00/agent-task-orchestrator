package provider

import (
	"bytes"
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type appQuotaFixture struct {
	model         string
	user, account string
	allowed       *bool
	limits        map[string]any
}

func TestAppServerQuotaEvidence(t *testing.T) {
	for _, scenario := range []string{"exhausted", "changed_account", "changed_model", "short_window", "missing_reset", "missing_permission", "workspace_limit", "resumed_without_permission", "matching_account"} {
		t.Run(scenario, func(t *testing.T) {
			req := workerRequest(t, ports.ProviderCodex, ports.WorkerAppServer)
			model, user, account := "example-model", "user-fixture", "account-fixture"
			allowed := false
			req.Agent.Model, req.Dispatch.Worker.Model, req.QuotaProbe = &model, &model, true
			req.Hooks.Event = func(context.Context, ports.ProviderEvent) error { return nil }
			work, err := filepath.EvalSymlinks(req.Worktree)
			if err != nil {
				t.Fatal(err)
			}
			reset := time.Now().Add(2 * time.Hour).Truncate(time.Second)
			primary := map[string]any{"usedPercent": 100, "resetsAt": reset.Unix()}
			child := &appChild{work: work, stdout: &bytes.Buffer{}, quota: &appQuotaFixture{
				model: model, user: user, account: account, allowed: &allowed, limits: map[string]any{"limitId": "codex", "primary": primary}}}
			binding, err := contract.Digest([]string{string(req.Dispatch.Run.Task.ID), "codex", "openai", model, user, account})
			if err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "changed_account":
				req.QuotaBinding = binding
				child.quota.account = "other-account"
			case "changed_model":
				req.QuotaBinding = binding
				child.quota.model = "other-model"
			case "short_window":
				primary["resetsAt"] = time.Now().Add(10 * time.Second).Unix()
			case "missing_reset":
				delete(primary, "resetsAt")
			case "missing_permission":
				child.quota.allowed = nil
			case "workspace_limit":
				child.quota.limits["rateLimitReachedType"] = "workspace_member_usage_limit_reached"
			case "resumed_without_permission":
				req.QuotaBinding = binding
				child.quota.allowed = nil
			case "matching_account":
				req.QuotaBinding = binding
				allowed = true
			}
			a := Adapter{Exec: recordedExec{workerHelp: ports.ProviderCodex, start: func(context.Context, ports.ExecRequest, ports.ExecHooks) (ports.ChildProcess, error) {
				return child, nil
			}}, Inspector: noSignals{}, Config: Config{Env: []string{}, Executables: map[ports.ProviderKind]string{ports.ProviderCodex: fixtureExecutable(t)},
				CodexHome: fixtureWorkerCodexHome(t), CodexLocalSockets: []string{}}}
			out, err := a.RunWorker(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			issued := slices.Contains(child.writes, "turn/start")
			switch scenario {
			case "exhausted":
				if issued || out.Quota == nil || out.Quota.Binding != binding || !out.Quota.ResetAt.Equal(reset) ||
					out.FailureCode == nil || *out.FailureCode != ports.ErrProviderQuota || bytes.Contains(out.Metadata, []byte(account)) {
					t.Fatalf("unbound quota evidence or issued turn: %+v %v", out, child.writes)
				}
			case "changed_account", "changed_model":
				if issued || out.Quota != nil || out.FailureCode == nil || *out.FailureCode != ports.ErrProviderBindingChanged {
					t.Fatalf("account/model substitution was accepted: %+v %v", out, child.writes)
				}
			case "resumed_without_permission":
				if issued || out.Quota != nil || out.FailureCode == nil || *out.FailureCode != "PROVIDER_QUOTA_UNVERIFIED" {
					t.Fatalf("unknown current quota was used as authorization: %+v %v", out, child.writes)
				}
			default:
				if !issued || out.Quota != nil || !out.Reported || out.Status != ports.WorkerCompleted {
					t.Fatalf("normal short/unknown window changed behavior: %+v %v", out, child.writes)
				}
			}
		})
	}
}
