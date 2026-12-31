package integrationtests

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// This is a test-only crash journal. One SQLite file and the temporary Git
// repository are shared by successive processes. The actual parent and task
// databases are never opened by this helper.
type trialProof struct {
	Format       int
	Issue        string
	Source       candidateSource
	Commit, Tree ports.GitOID
}

type trialRow struct {
	Proof         trialProof
	Version       int
	State, Reason string
	// Once registered, a lost ref must never be recreated by replay. Keep
	// this distinction even if the latest journal entry is a suspension.
	Registered bool
}

func (p trialProof) ref(t *testing.T) string {
	t.Helper()
	if !contract.ValidID(p.Issue, "request") || !contract.ValidID(string(p.Source.Checkout), "task") ||
		!contract.ValidOID(p.Commit) || !contract.ValidOID(p.Tree) {
		t.Fatal("invalid candidate identity")
	}
	data, err := json.Marshal(p)
	must(t, err)
	return "refs/ato/workflow-candidates/" + string(p.Source.Checkout) + "/" + string(contract.SHA256(data))
}

type trialStep struct {
	Proof  trialProof
	Status string
	Crash  string
}

func trialRead(t *testing.T, db *sql.DB, key string) trialRow {
	t.Helper()
	var raw []byte
	err := db.QueryRow("SELECT body FROM trial WHERE issuance=? ORDER BY version DESC LIMIT 1", key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return trialRow{}
	}
	must(t, err)
	return decode[trialRow](t, raw)
}

const trialExit = 75

func (s trialStep) crashAfter(stage string) {
	if s.Crash == stage {
		os.Exit(trialExit)
	}
}

// An intent precedes object creation. Persist the exact identity before
// pinning it. A ref alone never means registered. A retry reopens the same
// journal and compares the producer's independently reread observations.
func (s trialStep) run(t *testing.T, root string) trialRow {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(root, "trial.db"))
	must(t, err)
	defer db.Close()
	_, err = db.Exec("CREATE TABLE IF NOT EXISTS trial (issuance TEXT, version INTEGER, body BLOB, PRIMARY KEY (issuance,version))")
	must(t, err)
	row := trialRead(t, db, s.Proof.Issue)
	record := func(state, reason string) trialRow {
		t.Helper()
		if row.State == state && row.Reason == reason {
			return row
		}
		row.Version++
		row.Registered = row.Registered || state == "available"
		row.State, row.Reason = state, reason
		data, err := json.Marshal(row)
		must(t, err)
		_, err = db.Exec("INSERT INTO trial(issuance,version,body) VALUES(?,?,?)", row.Proof.Issue, row.Version, data)
		must(t, err)
		s.crashAfter(state)
		return row
	}
	if row.State == "revoked" {
		return row
	}
	if row.Version == 0 {
		if s.Status != "current" || s.Proof.Commit != "" || s.Proof.Tree != "" {
			return row
		}
		row.Proof = s.Proof
		return record("intent", "")
	}
	if s.Status == "unknown" {
		return record("suspended", "unknown")
	}
	if s.Status != "current" {
		return record("revoked", s.Status)
	}
	if s.Proof.Source != row.Proof.Source || s.Proof.Format != row.Proof.Format {
		return record("revoked", "binding_changed")
	}
	if s.Proof.Commit == "" {
		return row
	}
	if row.Proof.Commit == "" {
		row.Proof = s.Proof
		record("sealed", "")
	}
	if row.Proof != s.Proof {
		return record("revoked", "identity_changed")
	}
	ref := row.Proof.ref(t)
	repo := filepath.Join(root, "demo")
	git := func(args ...string) string { t.Helper(); return workflowGit(t, repo, args...) }
	commit := string(s.Proof.Commit)
	observed := git("for-each-ref", "--format=%(objectname)", ref)
	if observed == "" && !row.Registered && (row.State == "sealed" || row.State == "suspended") {
		git("update-ref", ref, commit, "") // Create only when absent.
		s.crashAfter("ref")
		observed = git("for-each-ref", "--format=%(objectname)", ref)
	}
	if observed != commit || git("rev-parse", commit+"^{tree}") != string(s.Proof.Tree) {
		return record("revoked", "ref_changed")
	}
	return record("available", "")
}

func (s trialStep) interrupt(t *testing.T, root, stage string) trialRow {
	t.Helper()
	s.Crash = stage
	data, err := json.Marshal(s)
	must(t, err)
	test, err := os.Executable()
	must(t, err)
	cmd := exec.CommandContext(t.Context(), test, "-test.run=^TestIsolatedHandoffCandidate$")
	cmd.Dir = root
	cmd.Env = []string{"HOME=" + root, "PATH=/usr/bin:/bin", "TMPDIR=" + root, "ATO_TEST_CANDIDATE_WRITER=1"}
	cmd.Stdin = bytes.NewReader(data)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != trialExit {
		t.Fatalf("did not interrupt after %q: %v\n%s", stage, err, out)
	}
	db, err := sql.Open("sqlite", filepath.Join(root, "trial.db"))
	must(t, err)
	defer db.Close()
	return trialRead(t, db, s.Proof.Issue)
}

func trialWriter(t *testing.T) {
	var step trialStep
	must(t, json.NewDecoder(os.Stdin).Decode(&step))
	step.run(t, ".")
	t.Fatal("missed crash point")
}

// Delete only the exact, already retired trial ref. No prefix deletion,
// workflow product mutation, branch reset or garbage collection.
func releaseTrial(t *testing.T, root string, proof trialProof) bool {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(root, "trial.db"))
	must(t, err)
	defer db.Close()
	row := trialRead(t, db, proof.Issue)
	if row.State != "revoked" || row.Proof != proof {
		return false
	}
	ref, repo := proof.ref(t), filepath.Join(root, "demo")
	current := workflowGit(t, repo, "for-each-ref", "--format=%(objectname)", ref)
	if current == "" {
		return true
	}
	if current != string(proof.Commit) {
		return false
	}
	workflowGit(t, repo, "update-ref", "-d", ref, current)
	return true
}
