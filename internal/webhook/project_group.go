package webhook

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
)

// A group name identifies operator configuration. Only the listed ATO aliases
// have templates. A path-like group name confers no filesystem access.
type projectGroupConfig struct {
	AnySender bool                       `json:"allow_any_sender,omitempty"`
	Senders   []string                   `json:"sender_open_ids,omitempty"`
	Projects  map[string]json.RawMessage `json:"projects"`
}
type projectGroup map[string]route

func compileGroups(configs map[string]projectGroupConfig, singles map[string]route, secret string) (map[string]projectGroup, projectGroup, error) {
	out := make(map[string]projectGroup)
	var open projectGroup
	for name, cfg := range configs {
		if !nonblank(name) || len(name) > 256 || len(cfg.Projects) == 0 || len(cfg.Projects) > 32 || secret == "" {
			return nil, nil, errors.New("project group needs a name, 1 to 32 projects and Feishu replies")
		}
		if cfg.AnySender && (open != nil || len(cfg.Senders) != 0) {
			return nil, nil, errors.New("only one open private project group may be configured and its sender list must be empty")
		}
		group := make(projectGroup)
		for repo, spec := range cfg.Projects {
			r, err := compileTaskRoute(routeConfig{SenderOpenIDs: cfg.Senders, Repo: repo, Spec: spec}, cfg.AnySender)
			if err != nil {
				return nil, nil, fmt.Errorf("project group %q, project %q: %w", name, repo, err)
			}
			group[repo] = r
		}
		if cfg.AnySender {
			open = group
		}
		for _, user := range cfg.Senders {
			if _, single := singles[user]; single || out[user] != nil {
				return nil, nil, errors.New("direct sender assigned to multiple routes or project groups")
			}
			out[user] = group
		}
	}
	return out, open, nil
}

func (cfg settings) groupFor(m message) projectGroup {
	if m.provider != "feishu" || m.app != cfg.feishu.app || !cfg.feishu.acceptsTenant(m.tenant, m.direct) || !feishuID(m.sender, "ou_") || m.sender == cfg.feishu.bot {
		return nil
	}
	if _, explicit := cfg.routes[m.chat]; explicit {
		return nil
	}
	if !m.direct {
		if cfg.feishu.openChats {
			return cfg.openGroup
		}
		return nil
	}
	if g := cfg.groups[m.sender]; g != nil {
		return g
	}
	if _, assigned := cfg.directRoutes[m.sender]; assigned {
		return nil
	}
	return cfg.openGroup
}

func (g projectGroup) selectProject(text string) (route, string, bool) {
	word, rest := splitWord(text)
	if word == "--repo" {
		name, material := splitWord(rest)
		r, ok := g[name]
		return r, material, ok && validMaterial(material, maxTaskBytes)
	}
	var selected route
	for _, word := range strings.FieldsFunc(text, func(c rune) bool {
		return !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_')
	}) {
		if r, ok := g[word]; ok {
			if selected.repo != "" && selected.repo != r.repo {
				return route{}, text, false
			}
			selected = r
		}
	}
	return selected, text, selected.repo != ""
}

const projectChoice = "project_choice"

// Reserve the inbound message, choose its template and consume any referenced
// draft in the same transaction. Retries never choose a second repository.
func (s *store) admitGroup(ctx context.Context, m message, g projectGroup, chat *chatSettings, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	key, err := m.key()
	if err != nil {
		return err
	}
	// Fingerprint the provider message before stripping a selector or replacing
	// a choice with its saved material. Redelivery must compare the original.
	fingerprint, err := contract.Digest([]any{"group-v1", m.chat, m.sender, m.kind, m.parent, m.root, m.target, m.material, m.direct, m.plain})
	if err != nil {
		return err
	}
	var prior string
	err = tx.QueryRowContext(ctx, "SELECT fingerprint FROM jobs WHERE key=?", key).Scan(&prior)
	if err == nil {
		if prior == string(fingerprint) {
			return nil
		}
		_, err = tx.ExecContext(ctx, "UPDATE jobs SET conflict_count=conflict_count+1,conflict_at=?,conflict_fingerprint=? WHERE key=?", now.UnixMilli(), string(fingerprint), key)
		if err != nil {
			return err
		}
		return tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	if err := bindStandaloneStatus(ctx, tx, &m, "", "", ""); err != nil {
		return err
	}

	var selected route
	var help string
	if m.kind == "" {
		r, material, ok := g.selectProject(m.material)
		if ok {
			selected, m.material = r, material
		} else {
			m.kind = projectChoice
			help = "请选择工程，直接回复这条消息并只写一个名称：" + strings.Join(slices.Sorted(maps.Keys(g)), "、") + "。"
		}
	} else {
		var draftKey, draftState string
		var material []byte
		if m.parent != "" && m.kind == inputCommand && m.target == "" {
			err = tx.QueryRowContext(ctx, `SELECT key,state,request FROM jobs WHERE provider=? AND tenant=? AND app=? AND chat_id=? AND sender_id=? AND direct=? AND kind=?
				AND (message_id=? OR (reply_id=? AND reply_state='sent'))`, m.provider, m.tenant, m.app, m.chat, m.sender, m.direct, projectChoice, m.parent, m.parent).Scan(&draftKey, &draftState, &material)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		r, exactChoice := g[strings.TrimSpace(m.material)]
		if draftState == "chosen" && exactChoice {
			return nil
		}
		if draftKey != "" && draftState == "awaiting_project" {
			if !exactChoice {
				help = "请回复原来的工程选择提示，只填写其中一个工程名。"
			} else {
				selected, m.kind, m.material = r, "", string(material)
				if err = expectOne(tx.ExecContext(ctx, "UPDATE jobs SET state='chosen',request=X'',repo=?,explicit_id=? WHERE key=? AND state='awaiting_project'", r.repo, key, draftKey)); err != nil {
					return err
				}
			}
		} else {
			repo, err := groupReference(ctx, tx, m)
			if err != nil {
				return err
			}
			if r, ok := g[repo]; ok {
				selected = r
			} else if !m.direct && (m.parent != "" || m.root != "") && m.target == "" {
				// A reply in an unrelated group conversation is not addressed to ATO.
				return nil
			} else if !(m.threaded && m.kind == inputCommand && m.target != "") {
				help = conversationHelp
			}
		}
	}
	job, err := chat.freezeCommand(m, selected, g)
	if err != nil {
		return err
	}
	job.fingerprint = string(fingerprint)
	job.notify = m.kind == ""
	if err = insertAdmission(ctx, tx, job, now); err != nil {
		return err
	}
	if err := freezeFeishuAssociation(ctx, tx, job); err != nil {
		return err
	}
	if help != "" {
		state := "rejected"
		if m.kind == projectChoice {
			state = "awaiting_project"
		}
		_, err = tx.ExecContext(ctx, `UPDATE jobs SET state=?,reply_state='pending',reply_text=? WHERE key=?`, state, help, job.key)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Bind status and input to the recorded task's repository, even if the new
// material names another project. Conflicting references yield no target.
func groupReference(ctx context.Context, tx *sql.Tx, m message) (string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT repo FROM jobs WHERE provider=? AND tenant=? AND app=? AND chat_id=? AND direct=? AND (?=0 OR sender_id=?) AND `+referenceableJob+` AND ((?<>'' AND kind='' AND task_id=?)
 OR message_id IN (?,?) OR (reply_id<>'' AND reply_state='sent' AND reply_id IN (?,?))) LIMIT 2`, m.provider, m.tenant, m.app, m.chat, m.direct, m.direct, m.sender, m.target, m.target, m.parent, m.root, m.parent, m.root)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var repo string
	for rows.Next() {
		if repo != "" {
			return "", nil
		}
		if err := rows.Scan(&repo); err != nil {
			return "", err
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if repo == "" && m.parent != "" {
		var sending bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM jobs WHERE provider=? AND tenant=? AND app=? AND chat_id=? AND direct=? AND (?=0 OR sender_id=?) AND reply_state='in_flight')`, m.provider, m.tenant, m.app, m.chat, m.direct, m.direct, m.sender).Scan(&sending); err != nil {
			return "", err
		}
		if sending {
			return "", errors.New("reply binding in flight")
		}
	}
	return repo, nil
}
