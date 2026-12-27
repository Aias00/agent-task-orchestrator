package projectsql

import (
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func (t *transaction) Principal(id ports.PrincipalID) (out ports.ProjectPrincipal, err error) {
	var active int
	err = t.row("SELECT id,kind,active FROM collab_principals WHERE id=$1", id).Scan(&out.ID, &out.Kind, &active)
	out.Active = active == 1
	return out, notFound(err)
}

func (t *transaction) PutPrincipal(p ports.ProjectPrincipal) error {
	return t.one(ports.ErrBindingChanged, `INSERT INTO collab_principals(id,kind,active) VALUES($1,$2,$3)
		ON CONFLICT(id) DO UPDATE SET active=excluded.active WHERE collab_principals.kind=excluded.kind`,
		p.ID, p.Kind, flag(p.Active))
}

func (t *transaction) Identity(i ports.VerifiedIdentity) (id ports.PrincipalID, err error) {
	err = t.row(`SELECT b.principal FROM collab_identities b JOIN collab_principals p ON p.id=b.principal
		WHERE b.issuer=$1 AND b.subject=$2 AND b.active=1 AND p.active=1`, i.Issuer, i.Subject).Scan(&id)
	return id, notFound(err)
}

func (t *transaction) PutIdentity(i ports.VerifiedIdentity, id ports.PrincipalID, active bool) error {
	return t.one(ports.ErrBindingChanged, `INSERT INTO collab_identities(issuer,subject,principal,active) VALUES($1,$2,$3,$4)
		ON CONFLICT(issuer,subject) DO UPDATE SET active=excluded.active WHERE collab_identities.principal=excluded.principal`,
		i.Issuer, i.Subject, id, flag(active))
}

func scanWorkspace(row Row) (out ports.Workspace, err error) {
	err = row.Scan(&out.ID, &out.Name, &out.Owner)
	return
}

func (t *transaction) Workspace(id ports.WorkspaceID) (ports.Workspace, error) {
	out, err := scanWorkspace(t.row("SELECT id,name,owner FROM collab_workspaces WHERE id=$1", id))
	return out, notFound(err)
}

func (t *transaction) InsertWorkspace(w ports.Workspace) error {
	return t.exec("INSERT INTO collab_workspaces(id,name,owner) VALUES($1,$2,$3)", w.ID, w.Name, w.Owner)
}

const memberJoin = " LEFT JOIN collab_members m ON m.project=p.id AND m.principal=$1 AND m.active=1 "
const projectDiscover = `(m.role IN ('admin','member') OR (m.role='guest' AND EXISTS (
	SELECT 1 FROM collab_issues i JOIN collab_issue_shares share ON share.issue=i.id
	WHERE i.project=p.id AND share.principal=$1 AND share.active=1)))`

func (t *transaction) Workspaces(actor ports.PrincipalID) ([]ports.Workspace, error) {
	return collect(t, scanWorkspace, `SELECT w.id,w.name,w.owner FROM collab_workspaces w
		WHERE w.owner=$1 OR EXISTS (SELECT 1 FROM collab_projects p`+memberJoin+
		" WHERE p.workspace=w.id AND "+projectDiscover+") ORDER BY w.id", actor)
}

func scanProject(row Row) (out ports.Project, err error) {
	var repos string
	if err = row.Scan(&out.ID, &out.Workspace, &out.Name, &repos); err == nil {
		out.Repositories, err = record.Decode[[]ports.RepoAlias](repos)
	}
	return
}

func (t *transaction) Project(id ports.ProjectID) (ports.Project, error) {
	out, err := scanProject(t.row("SELECT id,workspace,name,repositories FROM collab_projects WHERE id=$1", id))
	return out, notFound(err)
}

func (t *transaction) Projects(actor ports.PrincipalID, workspace ports.WorkspaceID) ([]ports.Project, error) {
	return collect(t, scanProject, `SELECT p.id,p.workspace,p.name,
		CASE WHEN m.role='guest' AND w.owner<>$1 THEN '[]' ELSE p.repositories END
		FROM collab_projects p JOIN collab_workspaces w ON w.id=p.workspace`+memberJoin+
		" WHERE (w.owner=$1 OR "+projectDiscover+") AND ($2='' OR w.id=$2) ORDER BY p.id", actor, workspace)
}

func (t *transaction) InsertProject(p ports.Project) error {
	repos, err := record.JSON(p.Repositories)
	if err != nil {
		return err
	}
	return t.exec("INSERT INTO collab_projects(id,workspace,name,repositories) VALUES($1,$2,$3,$4)",
		p.ID, p.Workspace, p.Name, repos)
}

func (t *transaction) ProjectRole(project ports.ProjectID, actor ports.PrincipalID) (role ports.ProjectRole, err error) {
	err = t.row(`SELECT CASE WHEN w.owner=$1 THEN 'admin' ELSE m.role END
		FROM collab_projects p JOIN collab_workspaces w ON w.id=p.workspace`+memberJoin+
		" WHERE p.id=$2 AND (w.owner=$1 OR m.role IS NOT NULL)", actor, project).Scan(&role)
	return role, notFound(err)
}

func (t *transaction) Members(project ports.ProjectID) ([]ports.ProjectMembership, error) {
	scan := func(row Row) (out ports.ProjectMembership, err error) {
		err = row.Scan(&out.Project, &out.Principal, &out.Role)
		out.Active = err == nil
		return
	}
	return collect(t, scan, `SELECT p.id,w.owner,'admin'
		FROM collab_projects p JOIN collab_workspaces w ON w.id=p.workspace
		JOIN collab_principals person ON person.id=w.owner AND person.active=1 WHERE p.id=$1
		UNION ALL
		SELECT m.project,m.principal,m.role FROM collab_members m
		JOIN collab_principals person ON person.id=m.principal AND person.active=1
		WHERE m.project=$1 AND m.active=1 ORDER BY 2`, project)
}

func (t *transaction) PutMember(m ports.ProjectMembership) error {
	if err := t.exec(`UPDATE collab_issue_shares SET active=0 WHERE principal=$1
		AND issue IN (SELECT id FROM collab_issues WHERE project=$2)
		AND ($3=0 OR $4<>'guest' OR NOT EXISTS (
			SELECT 1 FROM collab_members WHERE project=$2 AND principal=$1 AND role='guest' AND active=1))`,
		m.Principal, m.Project, flag(m.Active), m.Role); err != nil {
		return err
	}
	return t.exec(`INSERT INTO collab_members(project,principal,role,active) VALUES($1,$2,$3,$4)
		ON CONFLICT(project,principal) DO UPDATE SET role=excluded.role,active=excluded.active`,
		m.Project, m.Principal, m.Role, flag(m.Active))
}

func (t *transaction) Request(actor ports.PrincipalID, key ports.RequestKey, digest ports.SHA256) (ports.JSONDocument, error) {
	var retained string
	var prior ports.SHA256
	err := t.row("SELECT digest,receipt FROM collab_requests WHERE principal=$1 AND request_key=$2", actor, key).
		Scan(&prior, &retained)
	if missing(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if prior != digest {
		return nil, record.Error(ports.ErrRequestConflict)
	}
	return record.Document(retained), nil
}

func (t *transaction) SaveRequest(actor ports.PrincipalID, key ports.RequestKey, digest ports.SHA256, doc ports.JSONDocument) error {
	t.requestSaved = true
	return t.exec("INSERT INTO collab_requests(principal,request_key,digest,receipt) VALUES($1,$2,$3,$4)",
		actor, key, digest, string(doc))
}

func (t *transaction) SaveResourceRequest(actor ports.PrincipalID, key ports.RequestKey, digest ports.SHA256, doc ports.JSONDocument) error {
	if err := t.SaveRequest(actor, key, digest, doc); err != nil {
		return err
	}
	return t.exec("INSERT INTO collab_resource_pending(principal,request_key) VALUES($1,$2)", actor, key)
}

func (t *transaction) SettleRequest(actor ports.PrincipalID, key ports.RequestKey, digest ports.SHA256, result ports.JSONDocument) error {
	if err := t.UpdateResourceRequest(actor, key, digest, result); err != nil {
		return err
	}
	return t.exec("DELETE FROM collab_resource_pending WHERE principal=$1 AND request_key=$2", actor, key)
}

func (t *transaction) UpdateResourceRequest(actor ports.PrincipalID, key ports.RequestKey, digest ports.SHA256, result ports.JSONDocument) error {
	t.requestSaved = true
	return t.one(ports.ErrStaleRequest, "UPDATE collab_requests SET receipt=$1 WHERE principal=$2 AND request_key=$3 AND digest=$4",
		string(result), actor, key, digest)
}
