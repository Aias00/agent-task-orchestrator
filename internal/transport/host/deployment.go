package host

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"sync"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
)

// openDeployment binds the request to exactly one enrolled controller. Never
// consult the execution ledger to locate an ID, even on a failed controller read.
func (s *Services) openDeployment(ctx context.Context, caller ports.Caller, op ports.Operation, args map[string]any) (gateway.Backend, func() error, error) {
	var empty gateway.Backend
	switch op {
	case ports.OpWorktreeFacts, ports.OpGithubBoard, ports.OpGithubSync, ports.OpGithubRepoAdd, ports.OpGithubRepoUpdate, ports.OpGithubRepoRemove:
		return empty, nil, nil
	}
	session := s.requestSession()
	cp, err := session.taskController(ctx, caller, op, args)
	if err != nil {
		return empty, nil, err
	}
	queries := s.deploymentQueries(cp, caller)
	queries.guard = session.App.RejectMaterial
	b := NewClusterGateway(cp.Service, s.Gateway.Backend.Pricing, cp.Store.Ingress()).Backend
	b.Codec = s.Gateway.Backend.Codec
	b.Board, b.Notification = s.Gateway.Backend.Board, s.Gateway.Backend.Notification
	b.PreviewOrigin = SubmissionOrigin
	b.Queries = queries
	b.IngressAuthority = ports.LocalAuthority
	release := sync.OnceValue(cp.Close)
	b.Commands = deploymentCommands{Service: cp.Service, host: session, release: release}
	if op == ports.OpList {
		if path, ok := args["local_repo_path"].(string); ok {
			if caller != auth.LocalCaller() || args["node"] != nil && args["node"] != "local" {
				return empty, nil, errors.Join(contract.Error(ports.ErrUsage, nil), cp.Close())
			}
			bound, err := s.App.ResolveRepository(ctx, path)
			if err != nil {
				return empty, nil, errors.Join(err, cp.Close())
			}
			args["node"] = "local"
			delete(args, "local_repo_path")
			queries.checkout = &bound
		}
	}
	return b, release, nil
}

// taskController is called on a private request session. Background project
// dispatches use the same principal and repository checks as public admissions.
func (s *Services) taskController(ctx context.Context, caller ports.Caller, op ports.Operation, args map[string]any) (*LocalController, error) {
	if caller != auth.LocalCaller() {
		if _, err := s.Queries.Auth.Authorize(ctx, ports.AuthorityRequest{Operation: op, Caller: caller}); err != nil {
			return nil, err
		}
	}
	if !auth.PolicyCurrent(ctx) {
		return nil, contract.Error(ports.ErrStaleRequest, nil)
	}
	// Only per-request dependencies may be copied into the execution host.
	// Keep the authenticated policy separate from node transport credentials.
	repo, err := s.admissionRepository(ctx, caller, op, args)
	if err != nil {
		return nil, err
	}
	cp, err := s.openLocalController(ctx, repo)
	if err != nil {
		return nil, err
	}
	if caller != auth.LocalCaller() {
		principal, _ := auth.PrincipalFromContext(ctx)
		target, _ := args["task_id"].(string)
		grant := s.requestGrant(ctx, principal, cp.Node, caller, op, ports.TaskID(target))
		cp.Service.Auth = cluster.Grants{Authority: cp.Store, Principals: map[ports.PrincipalID]cluster.PrincipalGrant{caller.Principal: grant}}
	}

	if cfg, ok := auth.ConfigFromContext(ctx); ok {
		cp.Service.CurrentProtectedValues = cfg.ProtectedTokens
		requestGuard := materialGuard(cfg.CredentialNames, cfg.ProtectedTokens()...)
		nodeGuard := s.App.RejectMaterial
		s.App.RejectMaterial = func(raw []byte) bool { return requestGuard(raw) || nodeGuard != nil && nodeGuard(raw) }
	}
	if !auth.PolicyCurrent(ctx) {
		return nil, errors.Join(contract.Error(ports.ErrStaleRequest, nil), cp.Close())
	}
	return cp, nil
}

// ValidateSpec keeps host path resolution on the submitting CLI.
func (s *Services) ValidateSpec(ctx context.Context, c ports.Caller, src ports.SpecSource) (ports.ValidationReceipt, error) {
	if s.Controller == nil {
		return s.Queries.Validate(ctx, c, src)
	}
	if c != auth.LocalCaller() {
		return ports.ValidationReceipt{}, contract.Error(ports.ErrForbidden, nil)
	}
	// Paths and check files are resolved by the trusted local codec. For a
	// distributed graph use the controller's alias-only preview on every site.
	var fields map[string]json.RawMessage
	if json.Unmarshal(src.RawSpec, &fields) != nil {
		return ports.ValidationReceipt{}, contract.Error(ports.ErrInvalidSpec, nil)
	}
	_, integration := fields["integration_node_id"]
	_, final := fields["final_node_id"]
	if s.App.RejectMaterial != nil && s.App.RejectMaterial(src.RawSpec) {
		return ports.ValidationReceipt{}, contract.Error(ports.ErrInvalidSpec, nil)
	}
	if (src.Node != nil || integration || final) && (src.LocalRepoPath != "" || src.SpecDirectory != "" && src.Node != nil) {
		return ports.ValidationReceipt{}, contract.Error(ports.ErrInvalidRepo, nil)
	}
	session := s.requestSession()
	cp, err := session.OpenLocalController(ctx)
	if err != nil {
		return ports.ValidationReceipt{}, err
	}
	defer cp.Close()
	operator := c
	operator.Authority = ports.ClusterAuthority
	if src.Node != nil || integration || final {
		src.SpecDirectory = ""
		return cp.Service.Validate(ctx, operator, src)
	}
	// Static preview must still work before a worker is installed. Bind
	// this trusted CLI to the same session as admission, then let its
	// in-process codec resolve check files without publishing host paths.
	_, err = cp.Service.Auth.Authorize(ctx, ports.AuthorityRequest{Caller: operator, Operation: ports.OpValidate})
	if err != nil {
		return ports.ValidationReceipt{}, err
	}
	from := src.RetryFrom
	src.RetryFrom = nil
	view, err := session.App.Validate(ctx, c, src)
	if err != nil {
		return ports.ValidationReceipt{}, err
	}
	if src.RepoAlias != "" {
		if bound, pinned := cp.Node.Repositories[src.RepoAlias]; pinned {
			if view.Spec != nil && !repoMatches(bound, view.Spec.Repo) || view.Parent != nil && !repoMatches(bound, view.Parent.Spec.Repo) {
				return ports.ValidationReceipt{}, contract.Error(ports.ErrBindingChanged, nil)
			}
		}
	}
	if from != nil {
		if view.Spec == nil || view.Spec.Base == contract.WorkspaceBase {
			return ports.ValidationReceipt{}, contract.Error(ports.ErrUsage, nil)
		}
		if err = cp.Store.ValidateReplacement(ctx, *view.Spec, *from); err != nil {
			return ports.ValidationReceipt{}, err
		}
	}
	return view, cp.Store.CheckSession(ctx)
}

// A desktop server accepts only aliases from its pinned repository map.
// A peer alias with the same spelling never confers a local path grant.
func (s *Services) admissionRepository(ctx context.Context, c ports.Caller, op ports.Operation, args map[string]any) (*ports.Repository, error) {
	if op != ports.OpSubmit && op != ports.OpValidate {
		return nil, nil
	}
	alias, _ := args["repo"].(string)
	if id, ok := args["node"].(string); ok && id != "local" {
		return nil, nil
	}
	fields, _ := args["spec"].(map[string]any)
	_, integration := fields["integration_node_id"]
	_, final := fields["final_node_id"]
	if integration || final {
		raw, err := contract.Encode(fields)
		if err != nil {
			return nil, err
		}
		plan, err := contract.ClusterParentPlacement(ports.SpecSource{RepoAlias: ports.RepoAlias(alias), RawSpec: raw})
		if err != nil {
			return nil, err
		}
		if !usesLocalSite(plan) {
			return nil, nil
		}
	}
	a := ports.RepoAlias(alias)
	trust := s.Queries.Auth
	if cfg, ok := auth.ConfigFromContext(ctx); ok {
		trust = LocalTrust{Repos: cfg.Repositories, WorkspaceDir: s.App.WorkspaceDir}
	}
	if alias == "" {
		if _, explicit := args["node"]; explicit {
			return nil, contract.Error(ports.ErrInvalidRepo, nil)
		}
		if _, err := trust.Authorize(ctx, ports.AuthorityRequest{Caller: c, Operation: op, Workspace: true}); err != nil {
			return nil, err
		}
		raw, err := contract.Encode(args["spec"])
		if err != nil {
			return nil, err
		}
		if cfg, ok := auth.ConfigFromContext(ctx); ok && materialGuard(cfg.CredentialNames, cfg.ProtectedTokens()...)(raw) {
			return nil, contract.Error(ports.ErrInvalidSpec, nil)
		}
		key, _ := args["request_id"].(string)
		if op == ports.OpSubmit && !contract.ValidRequestKey(key) {
			return nil, contract.Error(ports.ErrUsage, nil)
		}
		digest, err := contract.Digest([]any{"local-workspace", c.Principal, ports.RequestKey(key)})
		if err != nil {
			return nil, err
		}
		repo := contract.WorkspaceRepository(s.App.WorkspaceDir, c.Principal, ports.TaskID("task-"+digest[:32]))
		if _, _, err = s.App.WorkspaceSpec(ports.SpecSource{RawSpec: raw}, repo); err != nil {
			return nil, err
		}
		repo.Alias = opaqueLocalAlias(repo)
		args["repo"] = string(repo.Alias)
		return &repo, nil
	}
	scope, err := trust.Authorize(ctx, ports.AuthorityRequest{Caller: c, Operation: op, Repo: &a})
	if err != nil {
		return nil, err
	}
	if scope.Repo == nil || scope.Repo.Alias != a {
		return nil, contract.Error(ports.ErrInvalidRepo, nil)
	}
	return scope.Repo, nil
}

func opaqueLocalAlias(repo ports.Repository) ports.RepoAlias {
	return ports.RepoAlias("repo-" + contract.SHA256([]byte(repo.Root))[:24])
}

// Authorization is evaluated from this request's authenticated policy. In
// particular, possession of an enrolled node's transport token is not a grant.
func (s *Services) requestGrant(ctx context.Context, p auth.Principal, local *cluster.Node, caller ports.Caller, op ports.Operation, target ports.TaskID) cluster.PrincipalGrant {
	cfg, ok := auth.ConfigFromContext(ctx)
	repos := s.Queries.Repos
	if ok {
		repos = cfg.Repositories
	}
	allowed := map[ports.RepoAlias]bool{}
	for alias, bound := range local.Repositories {
		if contract.IsWorkspace(s.App.WorkspaceDir, bound) {
			task := ports.TaskBinding{ID: ports.TaskID(filepath.Base(bound.Root)), Kind: ports.StandaloneTask, Repository: bound}
			trust := LocalTrust{WorkspaceDir: s.App.WorkspaceDir}
			// Workspace IDs are fixed at admission. A verified project link
			// authorizes only this evidence target, never repository discovery.
			if trust.visibleTask(task, p) || target == task.ID && trust.workspaceEvidence(ctx, caller, op, task) {
				allowed[alias] = true
			}
			continue
		}
		for a, enabled := range p.Repos {
			if registered, found := repos[a]; enabled && found && repoMatches(bound, registered) {
				allowed[alias] = true
			}
		}
	}
	byNode := map[ports.NodeID]map[ports.RepoAlias]bool{local.Binding.Node: allowed}
	peers := s.Controller.EmbeddedPeers()
	for id, aliases := range p.NodeGrants {
		peer, ok := peers[id]
		if !ok {
			continue
		}
		granted := map[ports.RepoAlias]bool{}
		for _, alias := range aliases {
			if slices.Contains(peer.Grants, alias) {
				granted[alias] = true
			}
		}
		if len(granted) != 0 {
			byNode[id] = granted
		}
	}
	return cluster.PrincipalGrant{Scopes: p.Scopes, Repositories: byNode}
}

// A server returns the durable controller receipt and nudges the same driver
// as the CLI. Only the CLI can request a synchronous, path-bound launch.
type deploymentCommands struct {
	cluster.Service
	host    *Services
	release func() error
}

// The CLI also accepts a bare question ID. Resolve it before admission so
// scoped answers and retries use the same command and occurrence fences.
func (d deploymentCommands) Answer(ctx context.Context, c ports.Caller, r ports.AnswerRequest) (ports.ControlReceipt, error) {
	if r.Target.TaskID != "" || r.Target.ChildTaskID != nil || r.Key == nil {
		return d.Service.Answer(ctx, c, r)
	}
	operator := auth.LocalCaller()
	operator.Authority = ports.ClusterAuthority
	if c != operator {
		return ports.ControlReceipt{}, contract.Error(ports.ErrUsage, nil)
	}
	id, err := d.host.Controller.AnswerTarget(ctx, c.Principal, *r.Key)
	if err != nil {
		return ports.ControlReceipt{}, err
	}
	if id == "" {
		var query ports.InboxRequest
		for {
			page, err := d.Service.Inbox(ctx, c, query)
			if err != nil {
				return ports.ControlReceipt{}, err
			}
			for _, question := range page.Items {
				if question.ID == r.QuestionID {
					if id != "" && id != question.TaskID {
						return ports.ControlReceipt{}, contract.Error(ports.ErrBindingChanged, nil)
					}
					id = question.TaskID
				}
			}
			if !page.HasMore {
				if id == "" && len(page.Unavailable) != 0 {
					return ports.ControlReceipt{}, contract.Error(ports.ErrNodeUnavailable, nil)
				}
				break
			}
			query.Page.Cursor = page.NextCursor
		}
	}
	if id == "" {
		return ports.ControlReceipt{}, contract.Error(ports.ErrNotFound, nil)
	}
	r.Target.TaskID = id
	return d.Service.Answer(ctx, c, r)
}

func (q deploymentQueries) Validate(ctx context.Context, c ports.Caller, src ports.SpecSource) (ports.ValidationReceipt, error) {
	if q.guard != nil && q.guard(src.RawSpec) {
		return ports.ValidationReceipt{}, contract.Error(ports.ErrInvalidSpec, nil)
	}
	return q.Service.Validate(ctx, c, src)
}

func (d deploymentCommands) Submit(ctx context.Context, c ports.Caller, q ports.SubmitRequest) (ports.SubmissionReceipt, error) {
	if !auth.PolicyCurrent(ctx) {
		return ports.SubmissionReceipt{}, contract.Error(ports.ErrStaleRequest, nil)
	}
	if d.host.App.RejectMaterial != nil && d.host.App.RejectMaterial(q.RawSpec) {
		return ports.SubmissionReceipt{}, contract.Error(ports.ErrInvalidSpec, nil)
	}
	result, err := d.Service.Submit(ctx, c, q)
	if err == nil {
		if err = d.release(); err == nil {
			err = d.host.wakeScheduler(ctx, result.Task.ID)
		}
	}
	return result, err
}

// Foreground is a trusted CLI wait on the exact admitted command. It
// cannot affect placement or bypass controller admission or replay checks.
func (d deploymentCommands) Resume(ctx context.Context, c ports.Caller, r ports.ResumeRequest) (ports.ControlReceipt, error) {
	if !r.Foreground {
		return d.Service.Resume(ctx, c, r)
	}
	trusted := auth.LocalCaller()
	trusted.Authority = ports.ClusterAuthority
	if c != trusted || r.Target.ChildTaskID != nil || r.Force {
		return ports.ControlReceipt{}, contract.Error(ports.ErrUsage, nil)
	}
	scope, err := d.Service.Auth.Authorize(ctx, ports.AuthorityRequest{Caller: c, Operation: ports.OpResume, Task: &r.Target})
	if err != nil {
		return ports.ControlReceipt{}, err
	}
	if scope.Task == nil || scope.Task.Kind != ports.StandaloneTask || scope.Task.Node == nil || *scope.Task.Node != d.Service.LocalSite.Binding {
		return ports.ControlReceipt{}, contract.Error(ports.ErrUnsupportedCapability, &r.Target.TaskID)
	}
	r.Foreground = false
	service := d.Service
	service.Wake = nil
	result, err := service.Resume(ctx, c, r)
	if err = errors.Join(err, d.release()); err != nil {
		return result, err
	}
	if result.Command == nil {
		return result, contract.Error(ports.ErrInvalidEvidence, &r.Target.TaskID)
	}
	submitted, err := d.host.dispatch(ctx, ports.SubmissionReceipt{Task: result.Task, Command: result.Command, RunID: result.RunID}, true)
	result.RunID, result.Detail = submitted.RunID, submitted.Detail
	if err == nil {
		result.State = ports.EffectApplied
	}
	return result, err
}

// CLI checkout filtering resolves one canonical repository identity, including
// aliases enrolled later for the same checkout, before the controller pages.
type deploymentQueries struct {
	cluster.Service
	local    *Services
	original ports.Caller
	checkout *ports.Repository
	guard    func([]byte) bool
}

func (s *Services) deploymentQueries(cp *LocalController, caller ports.Caller) *deploymentQueries {
	history := LocalQueries{Auth: cp.Service.Auth, enrolledHistory: cp.Store}
	cp.Service.ReadHistory = func(ctx context.Context, c ports.Caller, b ports.TaskBinding) (*ports.TaskHistorySummary, error) {
		if caller == auth.LocalCaller() {
			return cp.Store.TaskHistorySummary(ctx, b.ID, b.ParentID)
		}
		// Replacement IDs and operator reasons require separate disclosure.
		return history.historySummary(ctx, c, b)
	}
	return &deploymentQueries{Service: cp.Service, local: s, original: caller}
}

// Only the trusted local CLI can inspect the host observer. Admission and
// command inventory continue to come from the enrolled controller.
func (q deploymentQueries) RuntimeStatus(ctx context.Context, c ports.Caller) (ports.RuntimeReport, error) {
	report, err := q.Service.RuntimeStatus(ctx, c)
	if err != nil || q.original != auth.LocalCaller() {
		return report, err
	}
	local, err := q.local.Queries.RuntimeStatus(ctx, auth.LocalCaller())
	if err != nil {
		return ports.RuntimeReport{}, err
	}
	report.Observer, report.ActiveRuns, report.RunOwners = local.Observer, local.ActiveRuns, local.RunOwners
	report.Unresolved, report.HistoricalUnresolved = local.Unresolved, local.HistoricalUnresolved
	report.PendingCommands = append(report.PendingCommands, local.PendingCommands...)
	return report, nil
}

func (q deploymentQueries) Status(ctx context.Context, c ports.Caller, r ports.StatusRequest) (ports.StatusView, error) {
	out, err := q.Service.Status(ctx, c, r)
	if err == nil {
		out.Task.History, err = q.ReadHistory(ctx, c, out.Task.Task)
		if err == nil && q.original == auth.LocalCaller() && out.Task.Task.Kind == ports.StandaloneTask && out.Task.Task.Node != nil && out.Task.Task.Node.Node == "local" {
			out.Task.Followup, out.RetryLineage, err = q.local.Controller.LocalLinks(ctx, out.Task.Task.ID)
		}
	}
	return out, err
}

func (q deploymentQueries) List(ctx context.Context, c ports.Caller, r ports.ListRequest) (ports.TaskList, error) {
	r.LocalRepository = q.checkout
	out, err := q.Service.List(ctx, c, r)
	if err == nil && q.original == auth.LocalCaller() {
		err = q.local.Controller.LocalFollowups(ctx, out.Tasks)
	}
	return out, err
}

func (q deploymentQueries) Repositories(ctx context.Context, c ports.Caller) ([]ports.RepoAlias, error) {
	registered, err := q.local.Queries.Repositories(ctx, q.original)
	if cfg, ok := auth.ConfigFromContext(ctx); ok && q.original != auth.LocalCaller() {
		p, _ := auth.PrincipalFromContext(ctx)
		registered = nil
		for alias := range cfg.Repositories {
			if p.Repos[alias] {
				registered = append(registered, alias)
			}
		}
	}
	if err != nil {
		return nil, err
	}
	// The board uses this list for the host's registered checkout picker,
	// including aliases not yet bound by a first admission. Peer placements
	// come from the authorized inventory for each individual node.
	if _, board := auth.BoardAccessFrom(ctx); board {
		slices.Sort(registered)
		return registered, nil
	}
	visible, err := q.Service.Repositories(ctx, c)
	if err != nil {
		return nil, err
	}
	aliases := append(visible, registered...)
	slices.Sort(aliases)
	return slices.Compact(aliases), nil
}
