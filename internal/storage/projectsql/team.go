package projectsql

import (
	"context"
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

func scanTeam(row Row) (out ports.TeamResource, err error) {
	var body string
	err = row.Scan(&out.Project, &out.Kind, &out.Name, &out.Revision, &out.Actor, &body)
	if err != nil {
		return out, notFound(err)
	}
	if !json.Valid([]byte(body)) {
		return out, record.Error(ports.ErrStateCorrupt)
	}
	out.Body = json.RawMessage(body)
	return
}

func (t *transaction) TeamResource(project ports.ProjectID, kind ports.TeamKind, ref ports.TeamRef) (ports.TeamResource, error) {
	return scanTeam(t.row(`SELECT project,kind,name,revision,actor,body FROM collab_team_resources
  WHERE project=$1 AND kind=$2 AND name=$3 AND ($4=0 OR revision=$4) ORDER BY revision DESC LIMIT 1`, project, kind, ref.Name, ref.Revision))
}

func (t *transaction) TeamResources(project ports.ProjectID, kind ports.TeamKind) ([]ports.TeamResource, error) {
	return collect(t, scanTeam, `SELECT r.project,r.kind,r.name,r.revision,r.actor,r.body FROM collab_team_resources r
  WHERE r.project=$1 AND r.kind=$2 AND r.revision=(SELECT max(v.revision) FROM collab_team_resources v
  WHERE v.project=r.project AND v.kind=r.kind AND v.name=r.name) ORDER BY r.name`, project, kind)
}

func (t *transaction) InsertTeamResource(r ports.TeamResource) error {
	return t.exec("INSERT INTO collab_team_resources(project,kind,name,revision,actor,body) VALUES($1,$2,$3,$4,$5,$6)", r.Project, r.Kind, r.Name, r.Revision, r.Actor, string(r.Body))
}

func (t *transaction) Workflow(id ports.IssueID) (*ports.IssueWorkflow, error) {
	var body string
	err := t.row("SELECT body FROM collab_issue_workflow WHERE issue=$1", id).Scan(&body)
	if missing(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	workflow, err := record.Decode[ports.IssueWorkflow](body)
	return &workflow, err
}

func (t *transaction) AssignedWorkflows(project ports.ProjectID, principal ports.PrincipalID) ([]ports.IssueID, error) {
	return collect(t, func(row Row) (id ports.IssueID, err error) { err = row.Scan(&id); return }, `SELECT i.id FROM collab_issues i
   JOIN collab_issue_workflow w ON w.issue=i.id WHERE i.project=$1 AND i.assignee=$2 ORDER BY i.id`, project, principal)
}

func (t *transaction) PutWorkflow(id ports.IssueID, flow ports.IssueWorkflow) error {
	body, err := record.JSON(flow)
	if err != nil {
		return err
	}
	pending := flow.Repair.AwaitingReceipt()
	return t.exec(`INSERT INTO collab_issue_workflow(issue,body,repair_pending) VALUES($1,$2,$3)
   ON CONFLICT(issue) DO UPDATE SET body=excluded.body,repair_pending=excluded.repair_pending`, id, body, flag(pending))
}

func repairWorkflowIndex(ctx context.Context, db Executor) error {
	t := &transaction{ctx: ctx, db: db}
	settled, err := collect(t, func(row Row) (ports.IssueID, error) {
		var id ports.IssueID
		var body string
		if err := row.Scan(&id, &body); err != nil {
			return "", err
		}
		flow, err := record.Decode[ports.IssueWorkflow](body)
		if err != nil || flow.Repair.AwaitingReceipt() {
			return "", err
		}
		return id, nil
	}, "SELECT issue,body FROM collab_issue_workflow WHERE repair_pending=1")
	if err != nil {
		return err
	}
	for _, id := range settled {
		if id != "" {
			if err := t.exec("UPDATE collab_issue_workflow SET repair_pending=0 WHERE issue=$1", id); err != nil {
				return err
			}
		}
	}
	return nil
}
