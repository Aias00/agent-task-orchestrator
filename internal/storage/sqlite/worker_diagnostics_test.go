package sqlite

import (
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestWorkerDiagnosticReceiptsUseBoundRuntimeEvidence(t *testing.T) {
	store, ctx, task := fixtureLocal(t)
	node := ports.NodeBinding{Cluster: "fixture", Node: "execution", Instance: "startup"}
	b := task.Summary.Task
	b.Node = &node
	repo := b.Repository
	repo.Alias = "visible"
	repos := map[ports.RepoAlias]ports.Repository{repo.Alias: repo}
	run := ports.RunID("run-00000000000000000000000000000001")
	worker := ports.AgentSelection{Kind: ports.ProviderCodex, Transport: ports.WorkerAppServer}
	scope := contract.RunEnvironmentScope(b, run)
	var loginRef, witnessRef ports.EventRef
	reset := time.Now().Add(9 * time.Minute).UTC()
	if err := store.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO runs(id,task_id,kind,phase,created_at) VALUES(?,?,'initial','running',1)`, run, b.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET active_run_id=?,origin_kind='cluster' WHERE id=?`, run, b.ID); err != nil {
			return err
		}
		if _, err := store.event(ctx, tx, b.ID, &run, ports.RunEnvironmentSamplingEvent, ports.RunProcessEvent{Version: 1, Scope: scope,
			Declared: &ports.RunEnvironmentPolicy{Agent: worker.Kind, Transport: worker.Transport}}); err != nil {
			return err
		}
		dispatch, err := store.event(ctx, tx, b.ID, &run, "worker_dispatch_open", map[string]any{"attempt": 1, "worker": worker})
		if err != nil {
			return err
		}
		failure := map[string]any{"attempt": 1, "provider": worker.Kind, "runtime": worker.Transport, "dispatch_id": dispatch.ID,
			"source": "stderr", "category": "auth", "code": "AUTH_BLOCKED", "detail": "/private/fixture-account"}
		loginRef, err = store.event(ctx, tx, b.ID, &run, "worker_failure_evidence", failure)
		if err != nil {
			return err
		}
		failure["quota_binding"], _ = contract.Digest("fixture quota binding")
		failure["category"], failure["source"], failure["code"], failure["quota_reset_at"] =
			"quota", "account_rate_limits", ports.ErrProviderQuota, reset
		if _, err := store.event(ctx, tx, b.ID, &run, "worker_failure_evidence", failure); err != nil {
			return err
		}
		failure["source"], failure["code"], failure["failure_cause"] = "turn_event", ports.ErrExecutionUnknown, ports.FailureModelNotFound
		if _, err := store.event(ctx, tx, b.ID, &run, "worker_failure_evidence", failure); err != nil {
			return err
		}
		failure["provider"], failure["category"], failure["source"], failure["code"] = ports.ProviderCursor, "auth", "stderr", "AUTH_BLOCKED"
		if _, err := store.event(ctx, tx, b.ID, &run, "worker_failure_evidence", failure); err != nil {
			return err
		}
		fingerprint := contract.RunProcessFingerprint(run, ports.ProcessIdentity{PID: 42, Birth: "fixture"})
		if _, err := store.event(ctx, tx, b.ID, &run, ports.RunChildStartedEvent, ports.RunProcessEvent{Version: 1, Scope: scope,
			Attempt: 1, Fingerprint: fingerprint, Launch: &ports.WorkerLaunchEnvironment{Sandbox: ports.SandboxReadOnly}}); err != nil {
			return err
		}
		witnessRef, err = store.event(ctx, tx, b.ID, &run, ports.WorkerEnvironmentEvent, ports.RunProcessEvent{Version: 1,
			Scope: scope, Attempt: 1, Fingerprint: fingerprint,
			Witness: &ports.WorkerEnvironmentWitness{Source: "codex_thread_start", Sandbox: ports.SandboxReadOnly, AgentVersion: "0.171.0"}})
		return err
	}); err != nil {
		t.Fatal(err)
	}

	got, err := store.WorkerDiagnosticReceipts(ctx, &node, repos)
	if err != nil || len(got) != 4 {
		t.Fatalf("bound diagnostics = %+v, %v", got, err)
	}
	byKind := map[string]ports.WorkerDiagnosticReceipt{}
	for _, r := range got {
		if r.Provider != ports.ProviderCodex || r.Protocol != "app_server" || r.Node == nil || *r.Node != node ||
			r.Task != b.ID || r.Run != run || r.Repository != repo.Alias {
			t.Fatalf("receipt has incorrect binding: %+v", r)
		}
		byKind[r.Kind] = r
	}
	if login := byKind["cli_login"]; login.Fact.State != ports.WorkerFailedState || login.EventID != loginRef.ID {
		t.Fatalf("login receipt = %+v", login)
	}
	if witnessed := byKind["worker"]; witnessed.MeasuredVersion != "0.171.0" || witnessed.EventID != witnessRef.ID {
		t.Fatalf("version witness = %+v", witnessed)
	}
	if quota := byKind["quota"]; quota.Fact.ExpiresAt == nil || !quota.Fact.ExpiresAt.Equal(reset) {
		t.Fatalf("quota freshness = %+v", quota)
	}
	raw, err := json.Marshal(got)
	if err != nil || strings.Contains(string(raw), "fixture-account") || strings.Contains(string(raw), repo.Root) {
		t.Fatalf("private receipt data in %s, %v", raw, err)
	}
	restarted := node
	restarted.Instance = "replacement"
	for _, site := range []*ports.NodeBinding{nil, &restarted} {
		if got, err := store.WorkerDiagnosticReceipts(ctx, site, repos); err != nil || len(got) != 0 {
			t.Fatalf("foreign scope returned %+v, %v", got, err)
		}
	}
	repos["other"] = repo
	if got, err := store.WorkerDiagnosticReceipts(ctx, &node, repos); err != nil || len(got) != 0 {
		t.Fatalf("ambiguous alias returned %+v, %v", got, err)
	}
}
