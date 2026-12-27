package projectsql

import (
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

const visibleIssue = `SELECT i.document,i.position,CASE WHEN w.owner=$1 THEN 'admin' ELSE m.role END
	FROM collab_issues i JOIN collab_projects p ON p.id=i.project JOIN collab_workspaces w ON w.id=p.workspace` +
	memberJoin + `WHERE (w.owner=$1 OR m.role IN ('admin','member') OR (m.role='guest' AND EXISTS (
		SELECT 1 FROM collab_issue_shares share WHERE share.issue=i.id AND share.principal=$1 AND share.active=1)))`

func scanVisible(row Row) (out ports.VisibleIssue, err error) {
	var doc string
	if err = row.Scan(&doc, &out.Position, &out.Role); err == nil {
		out.Issue, err = record.Decode[ports.Issue](doc)
	}
	return
}

func (t *transaction) Issue(id ports.IssueID, actor ports.PrincipalID) (ports.VisibleIssue, error) {
	out, err := scanVisible(t.row(visibleIssue+" AND i.id=$2", actor, id))
	return out, notFound(err)
}

func (t *transaction) IssueRecord(issue ports.IssueID) (ports.Issue, error) {
	var doc string
	if err := t.row("SELECT document FROM collab_issues WHERE id=$1", issue).Scan(&doc); err != nil {
		return ports.Issue{}, notFound(err)
	}
	return record.Decode[ports.Issue](doc)
}

var escapeLike = strings.NewReplacer("!", "!!", "%", "!%", "_", "!_")

func (t *transaction) Issues(actor ports.PrincipalID, q ports.FindIssues, after int64, limit int) ([]ports.VisibleIssue, error) {
	return collect(t, scanVisible, visibleIssue+`
		AND ($2='' OR i.project=$2) AND ($3='' OR i.stage=$3) AND ($4='' OR i.assignee=$4)
		AND (lower(i.title) LIKE lower($5) ESCAPE '!' OR lower(i.objective) LIKE lower($5) ESCAPE '!')
		AND i.position>$6 ORDER BY i.position LIMIT $7`,
		actor, q.Project, q.Stage, q.Assignee, "%"+escapeLike.Replace(q.Search)+"%", after, limit)
}

func (t *transaction) InsertIssue(i ports.Issue) error {
	pos, err := t.nextPosition()
	if err != nil {
		return err
	}
	doc, err := record.JSON(i)
	if err != nil {
		return err
	}
	return t.exec(`INSERT INTO collab_issues(id,project,position,revision,title,objective,stage,assignee,document)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, i.ID, i.Project, pos, i.Revision, i.Title, i.Objective, i.Stage, i.Assignee, doc)
}

func (t *transaction) UpdateIssue(i ports.Issue, expected ports.Revision) error {
	doc, err := record.JSON(i)
	if err != nil {
		return err
	}
	return t.one(ports.ErrStaleRequest, `UPDATE collab_issues SET revision=$1,title=$2,objective=$3,
		stage=$4,assignee=$5,document=$6 WHERE id=$7 AND revision=$8`,
		i.Revision, i.Title, i.Objective, i.Stage, i.Assignee, doc, i.ID, expected)
}

func (t *transaction) PutIssueShare(issue ports.IssueID, actor ports.PrincipalID, active bool) error {
	return t.exec(`INSERT INTO collab_issue_shares(issue,principal,active) VALUES($1,$2,$3)
		ON CONFLICT(issue,principal) DO UPDATE SET active=excluded.active`, issue, actor, flag(active))
}

func (t *transaction) AppendEvent(event ports.IssueEvent) error {
	doc, err := record.JSON(event)
	if err != nil {
		return err
	}
	return t.exec(`INSERT INTO collab_events(issue,position,revision,document)
		SELECT $1,COALESCE(MAX(position),0)+1,$2,$3 FROM collab_events WHERE issue=$1`,
		event.Issue, event.Revision, doc)
}

func (t *transaction) Events(issue ports.IssueID, cursor int64, limit int) ([]ports.PositionedIssueEvent, error) {
	scan := func(row Row) (out ports.PositionedIssueEvent, err error) {
		var doc string
		if err = row.Scan(&out.Position, &doc); err == nil {
			out.Event, err = record.Decode[ports.IssueEvent](doc)
		}
		return
	}
	return collect(t, scan, `SELECT position,document FROM collab_events WHERE issue=$1 AND position>$2
		ORDER BY position LIMIT $3`, issue, cursor, limit)
}

func (t *transaction) ChangedFields(issue ports.IssueID, after ports.Revision) ([]string, error) {
	scan := func(row Row) (out ports.IssueEvent, err error) {
		var doc string
		if err = row.Scan(&doc); err == nil {
			out, err = record.Decode[ports.IssueEvent](doc)
		}
		return
	}
	events, err := collect(t, scan, "SELECT document FROM collab_events WHERE issue=$1 AND revision>$2", issue, after)
	if err != nil {
		return nil, err
	}
	fields := []string{}
	for _, event := range events {
		fields = append(fields, event.Fields...)
	}
	slices.Sort(fields)
	return slices.Compact(fields), nil
}

func scanLink(row Row) (out ports.IssueTaskLink, err error) {
	var primary, shared int
	err = row.Scan(&out.Issue, &out.Control.Authority, &out.Control.ID, &out.Root, &out.Purpose,
		&primary, &shared, &out.RequestKey, &out.Owner, &out.Actor)
	out.Primary, out.Shared = primary == 1, shared == 1
	return
}

const selectLinks = "SELECT issue,authority,control_id,root,purpose,is_primary,shared,request_key,owner,actor FROM collab_task_links"

func (t *transaction) Links(issue ports.IssueID) ([]ports.IssueTaskLink, error) {
	return collect(t, scanLink, selectLinks+" WHERE issue=$1 ORDER BY authority,control_id,root", issue)
}

func (t *transaction) PrimaryLink(control ports.TaskControl, root ports.TaskID) (ports.IssueTaskLink, error) {
	link, err := scanLink(t.row(selectLinks+" WHERE authority=$1 AND control_id=$2 AND root=$3 AND is_primary=1",
		control.Authority, control.ID, root))
	if missing(err) {
		return ports.IssueTaskLink{}, nil
	}
	return link, err
}

func (t *transaction) PutLink(l ports.IssueTaskLink) error {
	// A reference may be promoted within the same issue. The primary link's
	// owner can change its explicit sharing grant through a new issue CAS.
	return t.one(ports.ErrRequestConflict, `INSERT INTO collab_task_links
		(issue,authority,control_id,root,purpose,is_primary,shared,request_key,owner,actor) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
		ON CONFLICT(issue,authority,control_id,root) DO UPDATE SET
			purpose=excluded.purpose,is_primary=excluded.is_primary,shared=excluded.shared,
			request_key=CASE WHEN excluded.request_key='' THEN collab_task_links.request_key ELSE excluded.request_key END
		WHERE collab_task_links.owner=excluded.owner AND
			(collab_task_links.is_primary=0 OR (excluded.is_primary=1 AND collab_task_links.owner=excluded.actor))
		`, l.Issue, l.Control.Authority, l.Control.ID, l.Root, l.Purpose, flag(l.Primary), flag(l.Shared), l.RequestKey, l.Owner, l.Actor)
}
