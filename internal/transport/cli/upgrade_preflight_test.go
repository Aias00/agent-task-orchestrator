package cli

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func TestUpgradePreflightPinsReviewedRequest(t *testing.T) {
	root := canonicalTempDir(t)
	t.Setenv("ATO_HOME", filepath.Join(root, "state"))
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex"))
	call := func(success bool, args ...string) string {
		t.Helper()
		var out bytes.Buffer
		code, ok := RunStandalone(t.Context(), Options{Out: &out, Err: &out}, args)
		if !ok || (code == 0) != success {
			t.Fatalf("%v: %v, %d: %s", args, ok, code, &out)
		}
		return out.String()
	}
	// This test exercises closeout of pre-enrollment requests. Construct a
	// real legacy installation rather than creating a new deployment.
	if _, err := host.Maintenance(t.Context(), host.LayoutFromEnv(), "initialize", "local"); err != nil {
		t.Fatal(err)
	}
	call(true, "system", "initialize", "--target", "local", "--confirm")
	layout := host.LayoutFromEnv()
	// An unrelated parent awaiting review must not require a stop, including
	// when a historical request needs a reviewed closeout below.
	parents, err := sql.Open("sqlite", sqlite.ParentPath(layout.TasksDB))
	if err != nil {
		t.Fatal(err)
	}
	defer parents.Close()
	_, err = parents.Exec(`INSERT INTO workflows(id,owner,request_key,request_digest,spec_json,spec_digest,state_json,created_at,updated_at,status)
		VALUES('task-00000000000000000000000000000002','@local','parent','digest','{}','digest','{}',1,1,'blocked')`)
	if err != nil {
		t.Fatal(err)
	}
	call(true, "system", "upgrade-preflight")
	db, err := sql.Open("sqlite", layout.RequestsDB)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const task = "task-00000000000000000000000000000001"
	key, args := record.Digest([]byte("key")), record.Digest([]byte("args"))
	_, err = db.Exec("INSERT INTO requests(principal,key_hash,args_hash,operation,task_id,state,created_at) VALUES('@local',?,?,'recover',?,'unresolved',1)", key, args, task)
	if err != nil {
		t.Fatal(err)
	}
	call(false, "system", "upgrade-preflight")
	proof := []byte("operator review")
	if err := os.WriteFile(filepath.Join(root, "evidence"), proof, 0600); err != nil {
		t.Fatal(err)
	}
	item := map[string]any{"operator_disposition": "closed_after_review", "task_id": task, "key_sha256": key, "arguments_sha256": args, "operation": "recover", "ato_journal_state": "unresolved"}
	review := map[string]any{"recorded_at": time.Now().UTC(), "evidence_file": "evidence", "evidence_sha256": record.Digest(proof), "items": []any{item}}
	raw, err := json.Marshal(review)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "closeout.json")
	if err = os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	verify := []string{"system", "upgrade-preflight", "--closeout", path, "--sha256", string(record.Digest(raw))}
	if got := call(true, verify...); !strings.Contains(got, string(ports.ErrRequestUnresolved)) {
		t.Fatal("original incident missing from successful preflight")
	}
	_, err = db.Exec("UPDATE requests SET args_hash=?", record.Digest([]byte("other")))
	if err != nil {
		t.Fatal(err)
	}
	if got := call(false, verify...); !strings.Contains(got, "original request receipt differs") {
		t.Fatal(got)
	}
	if err = os.WriteFile(filepath.Join(root, "evidence"), []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := call(false, verify...); !strings.Contains(got, string(ports.ErrUsage)) {
		t.Fatal(got)
	}
}

func TestServerConfigCanReferenceOfflineRepository(t *testing.T) {
	root := canonicalTempDir(t)
	cfg := standaloneReloadConfig(t, root)
	cfg.Repositories["demo"] = filepath.Join(root, "missing")
	path := filepath.Join(root, "server.json")
	principal := cfg.Principals["alice"]
	principal.TokenEnv = "ATO_SERVER_TOKEN_REPO_TEST"
	cfg.Principals["alice"] = principal
	t.Setenv(principal.TokenEnv, strings.Repeat("a", 48))
	writeReloadConfig(t, path, cfg)
	got, err := LoadServerConfig(t.Context(), path)
	if err != nil || got.Repositories["demo"].Root != cfg.Repositories["demo"] {
		t.Fatalf("offline repository mapping lost: %v", err)
	}
}

func TestEmbeddedUpgradePreflightMatchesController(t *testing.T) {
	root := canonicalTempDir(t)
	t.Setenv("ATO_HOME", filepath.Join(root, "state"))
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex"))
	layout := host.LayoutFromEnv()
	if _, err := host.InitializeDesktop(t.Context(), layout); err != nil {
		t.Fatal(err)
	}
	check := func(draining bool) {
		t.Helper()
		report, err := host.UpgradePreflight(t.Context(), nil)
		if err != nil || report.Observer == nil || report.Draining != draining || report.ActiveRuns == nil || len(report.Document) == 0 {
			t.Fatalf("embedded preflight draining=%v observer=%v: %v", report.Draining, report.Observer, err)
		}
	}
	check(false)
	db, err := sql.Open("sqlite", filepath.Join(layout.StateRoot, "local-controller", "controller.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec("UPDATE controller_meta SET draining=1"); err != nil {
		t.Fatal(err)
	}
	check(true)
	if _, err = db.Exec(`INSERT INTO workflows(id,owner,request_key,request_digest,spec,spec_digest,state,created_at,updated_at)
 VALUES('task-00000000000000000000000000000002','@local','parent','digest','{}','digest','{"status":"running"}',1,1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := host.UpgradePreflight(t.Context(), nil); err == nil || !strings.Contains(err.Error(), string(ports.ErrBusy)) {
		t.Fatalf("unsettled controller allowed: %v", err)
	}
}
