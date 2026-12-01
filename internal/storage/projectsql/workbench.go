package projectsql

import (
	_ "embed"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

//go:embed workbench.sql
var WorkbenchSchema string

// UpgradeWorkbench upgrades the collaboration ledger in its maintenance transaction.

func scanWorkbench(row Row) (out ports.WorkbenchRecord, err error) {
	var doc string
	err = row.Scan(&out.Kind, &out.Scope, &out.ID, &out.Revision, &doc)
	out.Document = ports.JSONDocument(doc)
	return
}

func (t *transaction) WorkbenchRecord(kind, scope, id string, revision ports.Revision) (ports.WorkbenchRecord, error) {
	out, err := scanWorkbench(t.row(`SELECT kind,scope,id,revision,document FROM collab_workbench
		WHERE kind=$1 AND scope=$2 AND id=$3 AND (CAST($4 AS BIGINT)=0 OR revision=$4)
		ORDER BY revision DESC LIMIT 1`, kind, scope, id, revision))
	return out, notFound(err)
}

func (t *transaction) WorkbenchRecords(kind, scope, after string, limit int) ([]ports.WorkbenchRecord, error) {
	return collect(t, scanWorkbench, `SELECT r.kind,r.scope,r.id,r.revision,r.document FROM collab_workbench r
		WHERE r.kind=$1 AND r.scope=$2 AND r.id>$3 AND NOT EXISTS (
			SELECT 1 FROM collab_workbench next WHERE next.kind=r.kind AND next.scope=r.scope
			AND next.id=r.id AND next.revision>r.revision)
		ORDER BY r.id LIMIT $4`, kind, scope, after, limit)
}

func (t *transaction) PutWorkbenchRecord(r ports.WorkbenchRecord, previous ports.Revision) error {
	return t.one(ports.ErrStaleRequest, `INSERT INTO collab_workbench(kind,scope,id,revision,document)
		SELECT $1,$2,$3,$4,$5 WHERE $6=(
			SELECT COALESCE(MAX(revision),0) FROM collab_workbench WHERE kind=$1 AND scope=$2 AND id=$3)`,
		r.Kind, r.Scope, r.ID, r.Revision, string(r.Document), previous)
}
