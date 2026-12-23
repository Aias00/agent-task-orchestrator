package application

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

// Projects serves project collaboration through one repository and one task
// control authority. Use the same instance across REST, MCP, CLI and channels.
type Projects struct {
	Repository               ports.ProjectRepository
	Tasks                    ProjectTaskAuthority
	ResolveAttachment        func(context.Context, ports.Caller, ports.GitAttachment, *ports.GitAttachmentSource) (ports.GitAttachmentData, error)
	ResourceNode             ports.ProjectResourceNode
	ResourceAuth             ports.Authorizer
	TeamTasks                ports.TeamTaskAuthority
	TeamAuthorization        ports.Authorizer
	TeamNodes                func(context.Context, ports.Caller) ([]ports.NodeObservation, error)
	TriggerSourceCurrent     func(ports.ProjectID, string, string) ports.SHA256
	TriggerGrantCurrent      func(ports.Caller, ports.RepoAlias, ports.Scope) bool
	TriggerGrantCurrentCtx   func(context.Context, ports.Caller, ports.RepoAlias, ports.Scope) bool
	TriggerDelegationCurrent func(ports.Caller, ports.Caller, ports.RepoAlias, string) bool
}

var (
	_ ports.ProjectCommands            = (*Projects)(nil)
	_ ports.ProjectQueries             = (*Projects)(nil)
	_ ports.ProjectResources           = (*Projects)(nil)
	_ ports.ProjectWorkbenchService    = (*Projects)(nil)
	_ ports.ProjectAutomationService   = (*Projects)(nil)
	_ ports.ProjectDispatchService     = (*Projects)(nil)
	_ ports.ProjectProvisioningService = (*Projects)(nil)
	_ ports.ProjectIdentityService     = (*Projects)(nil)
)

// CurrentTriggerSource exposes the control-plane binding as a method so
// transports do not reach through the application aggregate's fields.
func (a *Projects) CurrentTriggerSource(project ports.ProjectID, rule, source string) ports.SHA256 {
	if a.TriggerSourceCurrent == nil {
		return ""
	}
	return a.TriggerSourceCurrent(project, rule, source)
}

func writeProject(ctx context.Context, repo ports.ProjectRepository, project ports.ProjectID, fn func(ports.ProjectWriteTx) error) error {
	return writeProjects(ctx, repo, []ports.ProjectID{project}, false, fn)
}

func dispatchWriteProject(ctx context.Context, repo ports.ProjectRepository, project ports.ProjectID, fn func(ports.ProjectWriteTx) error) error {
	return writeProjects(ctx, repo, []ports.ProjectID{project}, true, fn)
}

func writeProjects(ctx context.Context, repo ports.ProjectRepository, projects []ports.ProjectID, dispatch bool, fn func(ports.ProjectWriteTx) error) error {
	if scoped, ok := repo.(ports.ScopedProjectRepository); ok {
		if dispatch {
			return scoped.DispatchWriteProjects(ctx, projects, fn)
		}
		return scoped.WriteProjects(ctx, projects, fn)
	}
	if dispatch {
		return repo.DispatchWrite(ctx, fn)
	}
	return repo.Write(ctx, fn)
}

// ProjectIdentityAdmin is intended for trusted host provisioning. Login
// handlers only call Projects.ResolvePrincipal after verifying issuer/subject.
type ProjectIdentityAdmin struct {
	Repository ports.ProjectRepository
}

func (a ProjectIdentityAdmin) PutPrincipal(ctx context.Context, p ports.ProjectPrincipal) error {
	if (p.ID != "@local" && !contract.ValidRequestKey(string(p.ID))) ||
		(p.Kind != ports.HumanPrincipal && p.Kind != ports.ServicePrincipal) ||
		(p.ID == "@local" && (a.Repository.Control().Authority != ports.LocalAuthority || p.Kind != ports.HumanPrincipal)) {
		return api(ports.ErrUsage)
	}
	return a.Repository.Write(ctx, func(tx ports.ProjectWriteTx) error { return tx.PutPrincipal(p) })
}

func (a ProjectIdentityAdmin) Bind(ctx context.Context, i ports.VerifiedIdentity, p ports.PrincipalID, active bool) error {
	if p == "@local" || !identityValid(i) {
		return api(ports.ErrUsage)
	}
	return a.Repository.Write(ctx, func(tx ports.ProjectWriteTx) error {
		if person, err := tx.Principal(p); err != nil {
			return err
		} else if person.Kind != ports.HumanPrincipal {
			return api(ports.ErrForbidden)
		}
		return tx.PutIdentity(i, p, active)
	})
}

func identityValid(i ports.VerifiedIdentity) bool {
	return validText(i.Issuer, 512, true) && validText(i.Subject, 512, true)
}

func (a *Projects) ResolvePrincipal(ctx context.Context, i ports.VerifiedIdentity, origin ports.Origin) (out ports.Caller, err error) {
	if !identityValid(i) || (origin != ports.OriginREST && origin != ports.OriginMCP) {
		return out, api(ports.ErrAuthRequired)
	}
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		id, err := tx.Identity(i)
		if isCode(err, ports.ErrNotFound) {
			return api(ports.ErrAuthRequired)
		}
		if err == nil {
			out = ports.Caller{Principal: id, Authority: a.Repository.Control().Authority, Origin: origin}
		}
		return err
	})
	return out, err
}

func (a *Projects) principal(tx ports.ProjectReadTx, caller ports.Caller) (ports.ProjectPrincipal, error) {
	if caller.Authority != a.Repository.Control().Authority ||
		(caller.Origin != ports.OriginREST && caller.Origin != ports.OriginCLI && caller.Origin != ports.OriginMCP) ||
		(caller.Principal == "@local" && !trustedLocal(caller)) ||
		(caller.Authority == ports.LocalAuthority && caller.Origin == ports.OriginCLI && !trustedLocal(caller)) {
		return ports.ProjectPrincipal{}, api(ports.ErrForbidden)
	}
	p, err := tx.Principal(caller.Principal)
	if err == nil && !p.Active {
		return p, api(ports.ErrForbidden)
	}
	return p, err
}

func projectDigest(value any) (ports.SHA256, error) {
	doc, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	return contract.Digest(ports.JSONDocument(doc))
}

func readProjectRequest[T any](tx ports.ProjectReadTx, caller ports.Caller, key ports.RequestKey, op string, input any) (*T, ports.SHA256, error) {
	if !contract.ValidRequestKey(string(key)) {
		return nil, "", api(ports.ErrUsage)
	}
	digest, err := projectDigest([]any{op, input})
	if err != nil {
		return nil, "", err
	}
	prior, err := tx.Request(caller.Principal, key, digest)
	if err != nil || prior == nil {
		return nil, digest, err
	}
	var retained T
	if err := json.Unmarshal(prior, &retained); err != nil {
		return nil, "", api(ports.ErrStateCorrupt)
	}
	return &retained, digest, nil
}

func projectReplay[T any](tx ports.ProjectReadTx, caller ports.Caller, key ports.RequestKey, op string, input any) (T, bool, error) {
	prior, _, err := readProjectRequest[T](tx, caller, key, op, input)
	if err != nil || prior == nil {
		var zero T
		return zero, false, err
	}
	return *prior, true, nil
}

func projectRequest[T any](tx ports.ProjectWriteTx, caller ports.Caller, key ports.RequestKey, op string, input any,
	apply func() (T, error)) (T, error) {
	var zero T
	prior, digest, err := readProjectRequest[T](tx, caller, key, op, input)
	if err != nil {
		return zero, err
	}
	if prior != nil {
		return *prior, nil
	}
	out, err := apply()
	if err != nil {
		return zero, err
	}
	doc, err := json.Marshal(out)
	if err != nil {
		return zero, err
	}
	if err := tx.SaveRequest(caller.Principal, key, digest, doc); err != nil {
		return zero, err
	}
	return out, nil
}

func validText(value string, max int, required bool) bool {
	return utf8.ValidString(value) && len(value) <= max && !strings.ContainsRune(value, 0) &&
		(!required || strings.TrimSpace(value) != "")
}

func (a *Projects) CreateWorkspace(ctx context.Context, caller ports.Caller, key ports.RequestKey, name string) (out ports.Workspace, err error) {
	if !validText(name, 256, true) {
		return out, api(ports.ErrUsage)
	}
	err = a.Repository.Write(ctx, func(tx ports.ProjectWriteTx) error {
		p, err := a.principal(tx, caller)
		if err != nil {
			return err
		}
		if p.Kind != ports.HumanPrincipal {
			return api(ports.ErrForbidden)
		}
		out, err = projectRequest(tx, caller, key, "workspace.create", name, func() (ports.Workspace, error) {
			id, err := contract.NewID("workspace")
			if err != nil {
				return ports.Workspace{}, err
			}
			w := ports.Workspace{ID: ports.WorkspaceID(id), Name: name, Owner: caller.Principal}
			return w, tx.InsertWorkspace(w)
		})
		return err
	})
	return out, err
}

func (a *Projects) CreateProject(ctx context.Context, caller ports.Caller, key ports.RequestKey, workspace ports.WorkspaceID,
	name string, repositories []ports.RepoAlias) (out ports.Project, err error) {
	if !validText(name, 256, true) || len(repositories) > 128 {
		return out, api(ports.ErrUsage)
	}
	repos := append([]ports.RepoAlias{}, repositories...)
	slices.Sort(repos)
	for _, repo := range repos {
		if !contract.ValidAlias(string(repo)) {
			return out, api(ports.ErrInvalidRepo)
		}
	}
	repos = slices.Compact(repos)
	err = a.Repository.Write(ctx, func(tx ports.ProjectWriteTx) error {
		if _, err := a.principal(tx, caller); err != nil {
			return err
		}
		w, err := tx.Workspace(workspace)
		if err != nil {
			return err
		}
		if w.Owner != caller.Principal {
			return api(ports.ErrNotFound)
		}
		out, err = projectRequest(tx, caller, key, "project.create", []any{workspace, name, repos}, func() (ports.Project, error) {
			id, err := contract.NewID("project")
			if err != nil {
				return ports.Project{}, err
			}
			p := ports.Project{ID: ports.ProjectID(id), Workspace: workspace, Name: name, Repositories: repos}
			return p, tx.InsertProject(p)
		})
		return err
	})
	return out, err
}

func (a *Projects) projectRole(tx ports.ProjectReadTx, caller ports.Caller, project ports.ProjectID, access ports.ProjectAccess) error {
	if _, err := a.principal(tx, caller); err != nil {
		return err
	}
	role, err := tx.ProjectRole(project, caller.Principal)
	if err != nil {
		return err
	}
	if role == ports.ProjectGuest {
		return api(ports.ErrNotFound)
	}
	if access == ports.IssueAdmin && role != ports.ProjectAdmin {
		return api(ports.ErrForbidden)
	}
	return nil
}

func (a *Projects) ProjectForInsights(ctx context.Context, c ports.Caller, id ports.ProjectID) (out ports.Project, err error) {
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		if err := a.projectRole(tx, c, id, ports.IssueRead); err != nil {
			return err
		}
		out, err = tx.Project(id)
		return err
	})
	return
}

func (a *Projects) SetProjectMember(ctx context.Context, caller ports.Caller, key ports.RequestKey,
	m ports.ProjectMembership) (out ports.ProjectMembership, err error) {
	if m.Role != ports.ProjectAdmin && m.Role != ports.ProjectMember && m.Role != ports.ProjectGuest {
		return out, api(ports.ErrUsage)
	}
	err = writeProject(ctx, a.Repository, m.Project, func(tx ports.ProjectWriteTx) error {
		if err := a.projectRole(tx, caller, m.Project, ports.IssueAdmin); err != nil {
			return err
		}
		out, err = projectRequest(tx, caller, key, "project.member", m, func() (ports.ProjectMembership, error) {
			person, err := tx.Principal(m.Principal)
			if err != nil {
				return out, err
			}
			project, err := tx.Project(m.Project)
			if err != nil {
				return out, err
			}
			w, err := tx.Workspace(project.Workspace)
			if err != nil {
				return out, err
			}
			if w.Owner == m.Principal || m.Active && !person.Active || m.Role == ports.ProjectAdmin && person.Kind != ports.HumanPrincipal {
				return out, api(ports.ErrForbidden)
			}
			if err := tx.PutMember(m); err != nil {
				return out, err
			}
			return m, nil
		})
		return err
	})
	return out, err
}

func (a *Projects) Workspaces(ctx context.Context, caller ports.Caller) (out []ports.Workspace, err error) {
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		if _, err := a.principal(tx, caller); err != nil {
			return err
		}
		out, err = tx.Workspaces(caller.Principal)
		return err
	})
	return out, err
}

func (a *Projects) Projects(ctx context.Context, caller ports.Caller, workspace ports.WorkspaceID) (out []ports.Project, err error) {
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		if _, err := a.principal(tx, caller); err != nil {
			return err
		}
		out, err = tx.Projects(caller.Principal, workspace)
		return err
	})
	return out, err
}

func (a *Projects) ProjectMembers(ctx context.Context, caller ports.Caller, project ports.ProjectID) (out []ports.ProjectMembership, err error) {
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		if err := a.projectRole(tx, caller, project, ports.IssueRead); err != nil {
			return err
		}
		out, err = tx.Members(project)
		return err
	})
	return out, err
}

// DefaultLocalProject provides a durable personal project for the existing OS
// operator. Its first invocation fixes the configured repository aliases.
// The host calls it explicitly after migration.
func (a *Projects) DefaultLocalProject(ctx context.Context, caller ports.Caller, repos []ports.RepoAlias) (ports.Project, error) {
	if !trustedLocal(caller) || a.Repository.Control().Authority != ports.LocalAuthority {
		return ports.Project{}, api(ports.ErrForbidden)
	}
	ids := []any{"collaboration.default.v1", a.Repository.Control()}
	digest, err := projectDigest(ids)
	if err != nil {
		return ports.Project{}, err
	}
	wid := ports.WorkspaceID("workspace-" + digest[:32])
	pid := ports.ProjectID("project-" + digest[:32])
	if len(repos) > 128 {
		return ports.Project{}, api(ports.ErrUsage)
	}
	aliases := append([]ports.RepoAlias{}, repos...)
	slices.Sort(aliases)
	for _, alias := range aliases {
		if !contract.ValidAlias(string(alias)) {
			return ports.Project{}, api(ports.ErrInvalidRepo)
		}
	}
	aliases = slices.Compact(aliases)
	var out ports.Project
	err = a.Repository.Write(ctx, func(tx ports.ProjectWriteTx) error {
		if _, err := tx.Principal(caller.Principal); isCode(err, ports.ErrNotFound) {
			if err := tx.PutPrincipal(ports.ProjectPrincipal{ID: caller.Principal, Kind: ports.HumanPrincipal, Active: true}); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		if _, err := a.principal(tx, caller); err != nil {
			return err
		}
		p, err := tx.Project(pid)
		if err == nil {
			out = p
			return nil
		}
		if !isCode(err, ports.ErrNotFound) {
			return err
		}
		if err := tx.InsertWorkspace(ports.Workspace{ID: wid, Name: "Personal", Owner: caller.Principal}); err != nil {
			return err
		}
		out = ports.Project{ID: pid, Workspace: wid, Name: "Default", Repositories: aliases}
		return tx.InsertProject(out)
	})
	return out, err
}

// EnrollConfigured records a configured login on first installation. A
// subsequent migration preserves identity bindings and principal revocations.
func (a ProjectIdentityAdmin) EnrollConfigured(ctx context.Context, id ports.PrincipalID, personal bool) error {
	if !contract.ValidRequestKey(string(id)) {
		return api(ports.ErrUsage)
	}
	kind := ports.ServicePrincipal
	if personal {
		kind = ports.HumanPrincipal
	}
	return a.Repository.Write(ctx, func(tx ports.ProjectWriteTx) error {
		p, err := tx.Principal(id)
		if err == nil {
			if p.Kind != kind {
				return api(ports.ErrBindingChanged)
			}
			return nil
		}
		if !isCode(err, ports.ErrNotFound) {
			return err
		}
		if err := tx.PutPrincipal(ports.ProjectPrincipal{ID: id, Kind: kind, Active: true}); err != nil {
			return err
		}
		if personal {
			return tx.PutIdentity(ports.VerifiedIdentity{Issuer: "ato-config", Subject: string(id)}, id, true)
		}
		return nil
	})
}
