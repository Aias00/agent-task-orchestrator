package host

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/provider"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

func verifyCodexSession(ctx context.Context, home, id string) (bool, error) {
	path, err := findCodexRollout(ctx, home, id)
	return path != "", err
}

func findCodexRollout(ctx context.Context, home, id string) (string, error) {
	root, err := filepath.EvalSymlinks(home)
	if err != nil {
		return "", err
	}
	paths, err := filepath.Glob(filepath.Join(root, "state_*.sqlite"))
	if err != nil {
		return "", err
	}
	if len(paths) == 0 {
		return "", errors.New("Codex session index unavailable")
	}
	slices.Reverse(paths)
	var unavailable error
	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if !regularUnder(root, path) {
			continue
		}
		loc := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&_pragma=busy_timeout%282000%29"}
		db, err := sql.Open("sqlite", loc.String())
		if err != nil {
			unavailable = err
			continue
		}
		var rollout string
		err = db.QueryRowContext(ctx, "SELECT rollout_path FROM threads WHERE id=?", id).Scan(&rollout)
		_ = db.Close()
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			unavailable = err
			continue
		}
		if regularUnder(root, rollout) && codexHeaderMatches(rollout, id) {
			return rollout, nil
		}
	}
	return "", unavailable
}

func regularUnder(root, path string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil || real != filepath.Clean(path) {
		return false
	}
	rel, err := filepath.Rel(root, real)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	fi, err := os.Stat(real)
	return err == nil && fi.Mode().IsRegular()
}

func codexHeaderMatches(path, id string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	lines := bufio.NewScanner(f)
	lines.Buffer(make([]byte, 4096), 8<<20)
	var h struct {
		Type    string `json:"type"`
		Payload struct {
			ID string `json:"id"`
		} `json:"payload"`
	}
	return lines.Scan() && json.Unmarshal(lines.Bytes(), &h) == nil && h.Type == "session_meta" && h.Payload.ID == id
}

var submissionUUID = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

func codexSessionSelection(ctx context.Context, home, id string) []string {
	if !submissionUUID.MatchString(id) {
		return nil
	}
	path, err := findCodexRollout(ctx, home, id)
	if err != nil || path == "" {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	const maxTail = 16 << 20
	offset := max(0, info.Size()-maxTail)
	tail, err := io.ReadAll(io.NewSectionReader(f, offset, maxTail))
	if err != nil {
		return nil
	}
	for len(tail) > 0 {
		i := bytes.LastIndexByte(tail, '\n')
		line := tail[i+1:]
		// The first line of a truncated tail may start inside a record.
		if i < 0 && offset != 0 {
			break
		}
		tail = tail[:max(i, 0)]
		var record struct {
			Type    string                     `json:"type"`
			Payload map[string]json.RawMessage `json:"payload"`
		}
		if json.Unmarshal(line, &record) != nil || record.Type != "turn_context" || record.Payload == nil {
			continue
		}
		var args []string
		for _, names := range [][2]string{{"model", "model"}, {"effort", "model_reasoning_effort"}} {
			var value string
			if raw := record.Payload[names[0]]; json.Unmarshal(raw, &value) == nil && value != "" && !strings.ContainsRune(value, 0) {
				encoded, _ := json.Marshal(value)
				args = append(args, "-c", names[1]+"="+string(encoded))
			}
		}
		return args
	}
	return nil
}

func SubmissionOrigin(ctx context.Context, caller ports.Caller) (ports.SubmissionOrigin, error) {
	origin := ports.SubmissionOrigin{Kind: string(caller.Origin)}
	if caller.Origin != ports.OriginCLI {
		return origin, nil
	}
	kind := strings.ToLower(strings.TrimSpace(os.Getenv("ATO_SUBMISSION_KIND")))
	thread := strings.ToLower(strings.TrimSpace(os.Getenv("CODEX_THREAD_ID")))
	switch {
	case kind == "cursor":
		origin.Kind = "cursor"
	case kind == "agy" || kind == "" && os.Getenv("ANTIGRAVITY_CONVERSATION_ID") != "":
		origin.Kind = "agy"
	case kind == "codex" || kind == "" && thread != "":
		origin.Kind = "codex"
		if caller.Authority == ports.ClusterAuthority && caller.Principal != auth.LocalCaller().Principal {
			// A named controller CLI also needs current enrollment for this
			// queue. A local rollout alone cannot give it delivery rights.
			p, ok := auth.PrincipalFromContext(ctx)
			if !ok || p.Name != caller.Principal || p.Authority != caller.Authority ||
				!p.HasScope(ports.OpBoardNotificationRoute) || !slices.Contains(p.NotificationTargets[ports.ChannelCodex], thread) {
				return origin, nil
			}
		}
		if submissionUUID.MatchString(thread) {
			if ok, _ := verifyCodexSession(ctx, privateHome("CODEX_HOME", ".codex"), thread); ok {
				origin.SessionID = &thread
			}
		}
	}
	return origin, nil
}

func (l Layout) submissionOriginPolicy(ctx context.Context, caller ports.Caller, repo ports.Repository, origin ports.SubmissionOrigin) ports.InterventionDelivery {
	delivery := ports.InterventionDelivery{Destination: "workbench", State: ports.NoticeUnsupported, Reason: "ORIGIN_SESSION_UNVERIFIED"}
	if origin.SessionID == nil {
		return delivery
	}
	switch origin.Kind {
	case "dsh":
		if caller.Origin != ports.OriginMCP || !caller.DSHSession.Valid() || string(caller.DSHSession) != *origin.SessionID || !auth.PolicyCurrent(ctx) {
			return delivery
		}
		delivery.Destination = "origin_dsh_inbox"
	case "codex":
		target := strings.ToLower(*origin.SessionID)
		if !submissionUUID.MatchString(target) {
			return delivery
		}
		verified, err := verifyCodexSession(ctx, privateHome("CODEX_HOME", ".codex"), target)
		if err != nil || !verified {
			return delivery
		}
		delivery.Destination = "origin_codex"
		if queue, err := queueSender(l); err != nil || queue == nil || (provider.Adapter{}).ResolveExecutable(ports.ProviderCodex) == "" {
			delivery.Reason = "ORIGIN_QUEUE_UNAVAILABLE"
			return delivery
		}
	}
	policy, err := l.ParentNotificationPolicy(ctx, repo)
	switch {
	case err != nil:
		delivery.Reason = "NOTIFICATION_POLICY_UNAVAILABLE"
	case !policy.Enabled:
		delivery.State, delivery.Reason = ports.NoticeMuted, "NOTIFICATIONS_DISABLED"
	case slices.Contains(policy.Muted, repo.Key):
		delivery.State, delivery.Reason = ports.NoticeMuted, "REPOSITORY_MUTED"
	default:
		delivery.State, delivery.Reason = ports.NoticeAvailable, ""
	}
	return delivery
}
