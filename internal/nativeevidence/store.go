package nativeevidence

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	_ "modernc.org/sqlite"
)

// The collector uses SQLite backup to capture complete standalone snapshots.
// Immutable read-only connections also prevent creating or consulting sidecars.
func openEvidenceDB(ctx context.Context, path string) (*sql.DB, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("Missing evidence database: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("Missing evidence database: %s", filepath.Base(path))
	}
	loc := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&immutable=1"}
	db, err := sql.Open("sqlite", loc.String())
	if err != nil {
		return nil, err
	}
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

type evidenceTask struct {
	id, root, key, spec, digest, origin, status string
	originSession                               sql.NullString
}

func listEvidenceTasks(ctx context.Context, db *sql.DB) ([]evidenceTask, error) {
	rows, err := db.QueryContext(ctx, `SELECT id, repo_root, repo_key, spec_json, spec_sha256,
		origin_kind, origin_session_id, status FROM tasks ORDER BY updated_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var tasks []evidenceTask
	for rows.Next() {
		var task evidenceTask
		if err := rows.Scan(&task.id, &task.root, &task.key, &task.spec, &task.digest, &task.origin, &task.originSession, &task.status); err != nil {
			return nil, err
		}
		tasks = append(tasks, task)
	}
	return tasks, rows.Err()
}

func verifyState(ctx context.Context, artifacts map[string]string, state, taskID string, saved intent, calls []nativeCall) error {
	db, err := openEvidenceDB(ctx, artifacts[state+"/ato.db"])
	if err != nil {
		return err
	}
	defer db.Close()
	tasks, err := listEvidenceTasks(ctx, db)
	if err != nil {
		return err
	}
	if len(tasks) != 1 || taskID == "" || tasks[0].id != taskID {
		return fmt.Errorf("Duplicate/missing task")
	}
	task := tasks[0]
	if task.origin != "mcp" || task.originSession.Valid {
		return fmt.Errorf("Forged native origin")
	}
	wantRuns := 1
	if state == "synthetic" {
		wantRuns = 2
	}
	var count int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM runs WHERE task_id = ?", taskID).Scan(&count); err != nil {
		return err
	}
	if count != wantRuns {
		return fmt.Errorf("Duplicate/missing run")
	}
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM events WHERE task_id = ? AND kind = 'task_submitted'", taskID).Scan(&count); err != nil {
		return err
	}
	if count != 1 {
		return fmt.Errorf("Duplicate admission")
	}
	spec, err := contract.CanonicalJSON(ports.JSONDocument(task.spec))
	if err != nil || contract.SHA256(spec) != ports.SHA256(task.digest) {
		return fmt.Errorf("Frozen spec digest mismatch")
	}
	for _, call := range calls {
		data, err := decodeData[map[string]json.RawMessage](call)
		if err != nil {
			return err
		}
		if sha, exists := data["spec_sha256"]; exists {
			var observedID, observedSHA string
			if json.Unmarshal(data["task_id"], &observedID) != nil || json.Unmarshal(sha, &observedSHA) != nil ||
				observedID != taskID || observedSHA != task.digest {
				return fmt.Errorf("Task/spec changed during recovery")
			}
		}
	}
	if err := verifyJournal(ctx, artifacts[state+"/transport-requests.db"], task, saved); err != nil {
		return err
	}
	if state == "state" {
		return verifyWorkerState(ctx, db, task)
	}
	return verifyLifecycleState(ctx, db, task)
}

func verifyJournal(ctx context.Context, path string, task evidenceTask, saved intent) error {
	db, err := openEvidenceDB(ctx, path)
	if err != nil {
		return err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, "SELECT state, task_id, operation, key_hash, args_hash FROM requests")
	if err != nil {
		return err
	}
	defer rows.Close()

	var submitKey, submitArgs string
	submitCount := 0
	for rows.Next() {
		var state, operation, key, args string
		var taskID sql.NullString
		if err := rows.Scan(&state, &taskID, &operation, &key, &args); err != nil {
			return err
		}
		if state != "complete" || !taskID.Valid || taskID.String != task.id {
			return fmt.Errorf("Unresolved journal")
		}
		if operation == "submit" {
			submitCount++
			submitKey, submitArgs = key, args
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if submitCount != 1 {
		return fmt.Errorf("Duplicate journal submit")
	}
	var args struct {
		RequestID string `json:"request_id"`
	}
	if json.Unmarshal(saved.Arguments, &args) != nil || args.RequestID == "" {
		return fmt.Errorf("Journal does not corroborate the native intent")
	}
	_, digest, err := contract.LocalRequestDigest("submit", ports.JSONDocument(saved.Arguments), &ports.Repository{
		Root: task.root, Key: ports.RepoKey(task.key),
	})
	if err != nil || digest != ports.SHA256(submitArgs) ||
		contract.RequestKeyDigest(ports.RequestKey(args.RequestID)) != ports.SHA256(submitKey) {
		return fmt.Errorf("Journal does not corroborate the native intent")
	}
	return nil
}

func verifyWorkerState(ctx context.Context, db *sql.DB, task evidenceTask) error {
	if task.status != "completed" {
		return fmt.Errorf("Worker not completed")
	}
	var checks, markerPassed int
	err := db.QueryRowContext(ctx, `WITH latest AS (
		SELECT c.run_id, c.attempt FROM checks c
		LEFT JOIN runs r ON r.id = c.run_id AND r.task_id = c.task_id
		WHERE c.task_id = ? ORDER BY r.rowid DESC, c.attempt DESC, c.id DESC LIMIT 1
	)
	SELECT count(*), count(CASE WHEN c.criterion_id = 'marker' AND c.state = 'passed' THEN 1 END)
	FROM checks c JOIN latest l ON c.run_id = l.run_id AND c.attempt IS l.attempt
	WHERE c.task_id = ?`, task.id, task.id).Scan(&checks, &markerPassed)
	if err != nil {
		return err
	}
	if checks != 1 || markerPassed != 1 {
		return fmt.Errorf("Worker check failed")
	}
	return nil
}

func verifyLifecycleState(ctx context.Context, db *sql.DB, task evidenceTask) error {
	if task.status != "stopped" {
		return fmt.Errorf("Synthetic STOP failed")
	}
	var dispatches, resumes int
	err := db.QueryRowContext(ctx, `SELECT
		count(CASE WHEN kind = 'synthetic_native_boundary' THEN 1 END),
		count(CASE WHEN kind = 'task_resumed' THEN 1 END)
		FROM events WHERE task_id = ?`, task.id).Scan(&dispatches, &resumes)
	if err != nil {
		return err
	}
	if dispatches != 2 {
		return fmt.Errorf("Synthetic dispatch mismatch")
	}
	if resumes != 1 {
		return fmt.Errorf("Missing resume")
	}
	var timeout sql.NullInt64
	err = db.QueryRowContext(ctx, "SELECT timeout_seconds FROM runs WHERE task_id = ? AND kind = 'resume' ORDER BY rowid LIMIT 1", task.id).Scan(&timeout)
	if errors.Is(err, sql.ErrNoRows) || timeout.Valid {
		return fmt.Errorf("Unexpected legacy timeout on resume")
	}
	if err != nil {
		return err
	}
	var raw []byte
	if err := db.QueryRowContext(ctx, "SELECT detail_json FROM events WHERE task_id = ? AND kind = 'task_resumed'", task.id).Scan(&raw); err != nil {
		return err
	}
	var detail struct {
		Policy   string          `json:"execution_policy"`
		Deadline json.RawMessage `json:"execution_deadline"`
	}
	if json.Unmarshal(raw, &detail) != nil || detail.Policy != "observer_only" || !bytes.Equal(detail.Deadline, []byte("null")) {
		return fmt.Errorf("Resume execution policy missing")
	}
	return nil
}
