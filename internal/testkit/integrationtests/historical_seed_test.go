package integrationtests

import (
	"database/sql"
	"encoding/json"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
)

func seedHistoricalRows(t *testing.T, taskDB string, seed func(*sql.Tx)) {
	t.Helper()
	db, err := sql.Open("sqlite", sqlite.ProjectPath(taskDB))
	must(t, err)
	defer db.Close()
	tx, err := db.BeginTx(t.Context(), nil)
	must(t, err)
	defer tx.Rollback()
	seed(tx)
	must(t, tx.Commit())
}

func seedTriggerVersion(t *testing.T, db *sql.Tx, value ports.TriggerVersion) {
	t.Helper()
	doc, err := json.Marshal(value)
	must(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO collab_trigger_versions(project,rule,version,document) VALUES(?,?,?,?)`,
		value.Rule.Project, value.Rule.ID, value.Rule.Version, string(doc))
	must(t, err)
}

func seedTriggerRecord(t *testing.T, db *sql.Tx, value ports.TriggerRecord) {
	t.Helper()
	doc, err := json.Marshal(value)
	must(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO collab_trigger_deliveries(id,project,rule,version,position,at_ms,recipient,state,lease_until,document)
		VALUES(?,?,?,?,(SELECT COALESCE(MAX(position),0)+1 FROM collab_trigger_deliveries),?,?,?,?,?)`, value.Receipt.ID, value.Receipt.Project,
		value.Receipt.Rule, value.Receipt.Version, value.Receipt.At.UnixMilli(), value.Receipt.Recipient, value.Receipt.State, value.LeaseUntil.UnixMilli(), string(doc))
	must(t, err)
}

func seedVCSIntent(t *testing.T, db *sql.Tx, value ports.VCSIntent) {
	t.Helper()
	doc, err := json.Marshal(value)
	must(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO collab_vcs_intents(id,issue,position,state,lease_until,document,effect_key)
		VALUES(?,?,(SELECT COALESCE(MAX(position),0)+1 FROM collab_vcs_intents),?,?,?,?)`, value.Receipt.ID, value.Receipt.Subject.Issue,
		value.Receipt.State, value.LeaseUntil.UnixMilli(), string(doc), value.EffectKey)
	must(t, err)
}
