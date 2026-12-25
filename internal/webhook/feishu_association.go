package webhook

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/webhook/feishusession"
)

const associationPath = "/manage/feishu/associations"

type associationRequest struct {
	Action       string `json:"action"`
	RequestID    string `json:"request_id"`
	Conversation string `json:"conversation_id"`
	SourceKey    string `json:"source_key"`
	Task         string `json:"task_id"`
	Repo         string `json:"repo"`
	Query        bool   `json:"query"`
	Append       bool   `json:"append"`
	ID           string `json:"association_id"`
}

type association struct {
	ID           string            `json:"association_id"`
	Conversation string            `json:"conversation_id"`
	SourceKey    string            `json:"source_key"`
	Task         string            `json:"task_id"`
	Repo         string            `json:"repo"`
	Project      ports.ProjectID   `json:"project_id,omitempty"`
	Node         string            `json:"node,omitempty"`
	Operator     ports.PrincipalID `json:"operator"`
	Service      ports.PrincipalID `json:"service"`
	Query        bool              `json:"query"`
	Append       bool              `json:"append"`
	Created      int64             `json:"created_at_unix_ms"`
	Revoked      int64             `json:"revoked_at_unix_ms,omitempty"`
	source       message
}

func feishuTarget(m message) string {
	target := m.chat
	if m.direct {
		target = m.sender
	}
	return m.tenant + "/" + m.app + "/" + target
}

func (s submitter) feishuAccess(ctx context.Context, m message, task, repo, operation string) (ports.FeishuAccess, bool) {
	rt := catalog.Route{Method: http.MethodGet, Path: "/api/v1/tasks/{task_id}/feishu-access", Operation: ports.OpFeishuAccess}
	res, ok := s.callOperation(ctx, rt, map[string]any{"task_id": task, "target": feishuTarget(m), "operation": operation, "repo": repo}, "")
	var access ports.FeishuAccess
	return access, ok && res.OK && DecodeObject(res.Data, &access) && string(access.Task) == task && access.Operator != ""
}

func (h *ingress) manageFeishu(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	select {
	case h.slots <- struct{}{}:
		defer func() { <-h.slots }()
	default:
		http.Error(w, "receiver busy", http.StatusServiceUnavailable)
		return
	}
	token, bearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !bearer || !Visible(token, 4096) || strings.ContainsAny(token, " \t") || len(r.Header.Values("Authorization")) != 1 {
		http.Error(w, "personal bearer required", http.StatusUnauthorized)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<10))
	var req associationRequest
	if err != nil || !DecodeObject(raw, &req) {
		http.Error(w, "invalid association request", http.StatusBadRequest)
		return
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&req) != nil {
		http.Error(w, "invalid association request", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	// Management validates against ATO before committing and can exceed the
	// short provider callback write deadline.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(9 * time.Second))
	personal := h.ato
	personal.token = token
	var a association
	switch req.Action {
	case "grant":
		a, err = h.grantFeishu(ctx, personal, req)
	case "revoke":
		a, err = h.revokeFeishu(ctx, personal, req.ID)
	default:
		err = errAssociationUsage
	}
	switch {
	case errors.Is(err, errAssociationDenied):
		http.Error(w, FollowupDenied, http.StatusNotFound)
	case errors.Is(err, errAssociationUsage):
		http.Error(w, "invalid association request", http.StatusBadRequest)
	case errors.Is(err, errAssociationConflict):
		http.Error(w, "association request ID reused", http.StatusConflict)
	case err != nil:
		http.Error(w, "association receipt unavailable", http.StatusServiceUnavailable)
	default:
		writeJSON(w, a)
	}
}

var (
	errAssociationUsage    = errors.New("invalid association request")
	errAssociationDenied   = errors.New("association unavailable")
	errAssociationConflict = errors.New("association request conflict")
)

func (h *ingress) grantFeishu(ctx context.Context, personal submitter, req associationRequest) (association, error) {
	if req.ID != "" || !contract.ValidRequestKey(req.RequestID) || !feishusession.ValidID(req.Conversation) ||
		!contract.ValidRequestKey(req.SourceKey) || !contract.ValidID(req.Task, "task") ||
		req.Repo != "" && !contract.ValidAlias(req.Repo) || !(req.Query || req.Append) {
		return association{}, errAssociationUsage
	}
	a := association{Conversation: req.Conversation, SourceKey: req.SourceKey,
		Task: req.Task, Repo: req.Repo, Query: req.Query, Append: req.Append, Created: time.Now().UnixMilli()}
	var sourceConversation string
	err := h.store.db.QueryRowContext(ctx, `SELECT provider,tenant,app,message_id,chat_id,sender_id,direct,conversation_id
		FROM jobs WHERE key=? AND kind<>'chat_completion'`, req.SourceKey).
		Scan(&a.source.provider, &a.source.tenant, &a.source.app, &a.source.id, &a.source.chat, &a.source.sender, &a.source.direct, &sourceConversation)
	if errors.Is(err, sql.ErrNoRows) || err == nil && sourceConversation != a.Conversation {
		return association{}, errAssociationDenied
	}
	if err != nil {
		return association{}, err
	}
	route, allowed := h.cfg.followupRoutes(a.source)[a.Repo]
	if !allowed {
		return association{}, errAssociationDenied
	}
	a.Project, a.Node = route.project, route.node
	// Status is also required for the append preflight, but it does not grant
	// the conversation permission to ask for status.
	ops := []string{"query"}
	if req.Append {
		ops = append(ops, "append")
	}
	for _, op := range ops {
		owner, ownerOK := personal.feishuAccess(ctx, a.source, a.Task, a.Repo, op)
		if !ownerOK || owner.Service != "" || string(owner.Repo) != a.Repo {
			return association{}, errAssociationDenied
		}
		service, serviceOK := h.ato.feishuAccess(ctx, a.source, a.Task, a.Repo, op)
		if !serviceOK || service.Service == "" || owner.Operator != service.Operator ||
			owner.Repo != service.Repo || owner.Node != service.Node ||
			a.Node != "" && string(service.Node) != a.Node ||
			a.Operator != "" && (a.Operator != owner.Operator || a.Service != service.Service) {
			return association{}, errAssociationDenied
		}
		a.Operator, a.Service = owner.Operator, service.Service
	}
	digest, err := contract.Digest([]string{"feishu-association-v1", string(a.Operator), req.RequestID})
	if err != nil {
		return association{}, err
	}
	a.ID = string(digest)
	return h.store.saveAssociation(ctx, a)
}

func (h *ingress) revokeFeishu(ctx context.Context, personal submitter, id string) (association, error) {
	if !contract.ValidSHA(ports.SHA256(id)) {
		return association{}, errAssociationUsage
	}
	a, err := readAssociation(ctx, h.store.db, "a.id=?", id)
	if errors.Is(err, sql.ErrNoRows) {
		return association{}, errAssociationDenied
	}
	if err != nil {
		return association{}, err
	}
	p, ok := personal.feishuAccess(ctx, a.source, a.Task, a.Repo, "revoke")
	if !ok || p.Service != "" {
		return association{}, errAssociationDenied
	}
	if p.Operator != a.Operator && !personal.canMaintain(ctx) {
		return association{}, errAssociationDenied
	}
	if err := expectOne(h.store.db.ExecContext(ctx, `UPDATE feishu_associations SET revoked_at=CASE WHEN revoked_at=0 THEN ? ELSE revoked_at END WHERE id=?`,
		time.Now().UnixMilli(), a.ID)); err != nil {
		return association{}, err
	}
	return readAssociation(ctx, h.store.db, "a.id=?", a.ID)
}

func (s submitter) canMaintain(ctx context.Context) bool {
	// Runtime status requires global maintain scope. Its HTTP status is enough
	// to check that grant without downloading the runtime inventory.
	s.endpoint = strings.TrimSuffix(s.endpoint, submitPath)
	req, err := s.request(ctx, http.MethodGet, "/api/v1/runtime", "", nil)
	if err != nil {
		return false
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

type rowReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func readAssociation(ctx context.Context, db rowReader, where string, args ...any) (association, error) {
	var a association
	err := db.QueryRowContext(ctx, `SELECT a.id,a.conversation_id,a.source_key,a.task_id,a.repo,a.project_id,a.route_node,
		a.operator,a.service,a.can_query,a.can_append,a.created_at,a.revoked_at,
		j.provider,j.tenant,j.app,j.message_id,j.chat_id,j.sender_id,j.direct
		FROM feishu_associations a JOIN jobs j ON j.key=a.source_key WHERE `+where, args...).
		Scan(&a.ID, &a.Conversation, &a.SourceKey, &a.Task, &a.Repo, &a.Project, &a.Node,
			&a.Operator, &a.Service, &a.Query, &a.Append, &a.Created, &a.Revoked,
			&a.source.provider, &a.source.tenant, &a.source.app, &a.source.id, &a.source.chat, &a.source.sender, &a.source.direct)
	return a, err
}

func (s *store) saveAssociation(ctx context.Context, a association) (association, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return association{}, err
	}
	defer tx.Rollback()
	old, err := readAssociation(ctx, tx, "a.id=?", a.ID)
	switch {
	case err == nil:
		if old.Conversation != a.Conversation || old.SourceKey != a.SourceKey || old.Task != a.Task ||
			old.Repo != a.Repo || old.Project != a.Project || old.Node != a.Node || old.Service != a.Service ||
			old.Query != a.Query || old.Append != a.Append {
			return association{}, errAssociationConflict
		}
		return old, tx.Commit()
	case !errors.Is(err, sql.ErrNoRows):
		return association{}, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE feishu_associations SET revoked_at=?
		WHERE conversation_id=? AND task_id=? AND revoked_at=0 AND operator=? AND service=?`,
		a.Created, a.Conversation, a.Task, a.Operator, a.Service)
	if err != nil {
		return association{}, err
	}
	var other bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM feishu_associations WHERE conversation_id=? AND task_id=? AND revoked_at=0)`,
		a.Conversation, a.Task).Scan(&other); err != nil {
		return association{}, err
	}
	if other {
		return association{}, errAssociationDenied
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO feishu_associations
		(id,conversation_id,source_key,task_id,repo,project_id,route_node,operator,service,can_query,can_append,created_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`, a.ID, a.Conversation, a.SourceKey, a.Task, a.Repo, a.Project, a.Node,
		a.Operator, a.Service, a.Query, a.Append, a.Created)
	if err != nil {
		return association{}, err
	}
	return a, tx.Commit()
}

func (s *store) admitSpecial(ctx context.Context, a admission, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := insertAdmission(ctx, tx, a, now); err != nil {
		return err
	}
	if a.message.kind == newTopicCommand {
		_, err = tx.ExecContext(ctx, `UPDATE jobs SET state='done',reply_state='pending',reply_text='已开始新的讨论。'
			WHERE key=? AND kind='new_topic' AND state='pending'`, a.key)
	} else {
		err = freezeFeishuAssociation(ctx, tx, a)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

// Bind the grant at admission. A later grant cannot authorize a waiting
// callback, and replacing a grant makes old queued work fail closed.
func freezeFeishuAssociation(ctx context.Context, tx *sql.Tx, a admission) error {
	m := a.message
	if !m.threaded || m.target == "" || m.kind != followupCommand && m.kind != inputCommand {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE jobs AS job SET association_id=COALESCE(
		(SELECT a.id FROM feishu_associations a JOIN jobs j ON j.key=a.source_key
		  WHERE a.conversation_id=job.conversation_id AND a.task_id=?
		  AND a.revoked_at=0 AND j.sender_id=job.sender_id), 'none')
		WHERE job.key=? AND job.state='pending' AND job.association_id='' AND job.fingerprint=?`,
		m.target, a.key, a.fingerprint)
	return err
}

func (cfg settings) resolveAssociation(ctx context.Context, store *store, m message, id, operation string) (association, bool, error) {
	a, err := readAssociation(ctx, store.db, "a.id=? AND a.revoked_at=0", id)
	if errors.Is(err, sql.ErrNoRows) {
		return a, false, nil
	}
	if err != nil {
		return a, false, err
	}
	r, allowed := cfg.followupRoutes(m)[a.Repo]
	if !allowed || m.target != a.Task || r.project != a.Project || r.node != a.Node || a.Conversation != m.conversation ||
		a.source.provider != m.provider || a.source.tenant != m.tenant || a.source.app != m.app ||
		a.source.chat != m.chat || a.source.sender != m.sender || a.source.direct != m.direct ||
		!(operation == "query" && a.Query || operation == "append" && a.Append) {
		return a, false, nil
	}
	return a, true, nil
}

func (w *controlWorker) authorizeAssociation(ctx context.Context, m message, a association, operation string) (bool, error) {
	access, ok := w.ato.feishuAccess(ctx, m, a.Task, a.Repo, operation)
	if !ok || access.Operator != a.Operator || access.Service != a.Service || string(access.Repo) != a.Repo || a.Node != "" && string(access.Node) != a.Node {
		return false, ctx.Err()
	}
	return w.store.activeAssociation(ctx, a.ID)
}

func (s *store) activeAssociation(ctx context.Context, id string) (bool, error) {
	var active bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM feishu_associations WHERE id=? AND revoked_at=0)`, id).Scan(&active)
	return active, err
}

type inputDelivery struct {
	Revision              ports.Revision
	Withdrawn, Superseded bool
	CoveredBy             ports.RunID
}

func (w *controlWorker) associatedInputDelivery(ctx context.Context, r replyIntent, a association) (inputDelivery, error) {
	var delivery inputDelivery
	inputID := r.inputID
	delivery.Revision = r.inputRevision
	if r.kind == followupCommand {
		err := w.store.db.QueryRowContext(ctx, `SELECT input_receipt_id,input_receipt_revision FROM jobs
			WHERE association_id=? AND task_id=? AND kind='input' AND state='done'
			  AND outcome='followup_input_stored' AND input_receipt_revision>0
			ORDER BY input_receipt_revision DESC LIMIT 1`, a.ID, a.Task).Scan(&inputID, &delivery.Revision)
		if errors.Is(err, sql.ErrNoRows) {
			return inputDelivery{}, nil
		}
		if err != nil {
			return inputDelivery{}, err
		}
	}
	if !contract.ValidID(inputID, "input") || delivery.Revision <= 0 {
		return delivery, nil
	}
	res, ok := w.ato.taskRequest(ctx, http.MethodGet, a.Task, "/surface?details=true", "", nil, 256<<10)
	var view presentation.TaskSurface
	if !ok || !res.OK || !DecodeObject(res.Data, &view) || view.Version != 1 ||
		view.Task.ID != ports.TaskID(a.Task) || view.Task.Repo != ports.RepoAlias(a.Repo) || view.Details == nil {
		return delivery, ctx.Err()
	}
	for _, input := range view.Details.Inputs {
		delivery.Withdrawn = delivery.Withdrawn || input.Withdraws == inputID
		delivery.Superseded = delivery.Superseded || input.Supersedes == inputID
	}
	if delivery.Withdrawn || delivery.Superseded {
		return delivery, nil
	}
	for _, receipt := range view.Details.Receipts {
		if receipt.Revision >= delivery.Revision && (receipt.Stage == "covered" || receipt.Stage == "acknowledged") && contract.ValidID(string(receipt.Run), "run") {
			delivery.CoveredBy = receipt.Run
			return delivery, nil
		}
	}
	if view.Task.Inputs != nil && view.Task.Inputs.Covered != nil {
		coverage := view.Task.Inputs.Covered
		if coverage.Revision >= delivery.Revision && contract.ValidID(string(coverage.Run), "run") {
			delivery.CoveredBy = coverage.Run
		}
	}
	return delivery, nil
}

func (w *controlWorker) appendAssociatedInput(ctx context.Context, c *control, a association) (ports.Revision, ports.ErrorCode) {
	body, _ := json.Marshal(map[string]string{"text": c.material})
	res, ok := w.ato.taskRequest(ctx, http.MethodPost, a.Task, "/inputs", c.key, body, maxReceiptBytes)
	if !ok {
		return 0, ""
	}
	if res.Error != nil {
		return 0, res.Error.Code
	}
	var receipt ports.InputRecord
	if !DecodeObject(res.Data, &receipt) || string(receipt.TaskID) != a.Task || string(receipt.Key) != c.key ||
		!contract.ValidID(receipt.ID, "input") || receipt.Revision <= 0 {
		return 0, ""
	}
	c.inputID, c.inputRevision = receipt.ID, receipt.Revision
	return c.inputRevision, ""
}
