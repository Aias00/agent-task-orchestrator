package observer

import (
	"context"
	"errors"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type QueueConfig struct {
	Exec interface {
		Run(context.Context, ports.ExecRequest, ports.ExecHooks) (ports.ProcessResult, error)
	}
	Binary      string
	CodexHome   string
	Directory   string
	Environment []string // Explicit allowlisted environment, never inherited here.
	// VerifySession must verify the read-only index and rollout header for this
	// exact Codex home. False means definitely invalid. Unavailability is an error.
	VerifySession func(context.Context, string, string) (bool, error)
}

type QueueSender struct{ c QueueConfig }

var _ ports.NoticeSender = (*QueueSender)(nil)

const uuidPattern = `[0-9A-Fa-f]{8}(?:-[0-9A-Fa-f]{4}){3}-[0-9A-Fa-f]{12}`

var (
	uuid        = regexp.MustCompile(`^` + uuidPattern + `$`)
	receiptLine = regexp.MustCompile(`^Queued message (` + uuidPattern + `) for thread (` + uuidPattern + `)\.?$`)
)

func NewQueueSender(c QueueConfig) (*QueueSender, error) {
	if c.Exec == nil || c.VerifySession == nil || !filepath.IsAbs(c.Binary) || !filepath.IsAbs(c.CodexHome) || !filepath.IsAbs(c.Directory) {
		return nil, errConfig
	}
	env := make([]string, 0, len(c.Environment)+1)
	for _, pair := range c.Environment {
		name, _, ok := strings.Cut(pair, "=")
		if !ok {
			return nil, errConfig
		}
		switch name {
		case "PATH", "LANG", "LC_ALL", "LC_CTYPE", "TMPDIR":
			env = append(env, pair)
		default:
			return nil, errConfig
		}
	}
	c.Environment = append(env, "CODEX_HOME="+c.CodexHome)
	return &QueueSender{c: c}, nil
}

func (q *QueueSender) VerifyTarget(ctx context.Context, target string) (bool, error) {
	if !uuid.MatchString(target) {
		return false, nil
	}
	ok, err := q.c.VerifySession(ctx, q.c.CodexHome, strings.ToLower(target))
	if err != nil {
		return false, errUnavailable
	}
	return ok, nil
}

func (q *QueueSender) Send(ctx context.Context, a ports.NoticeAttempt) (*ports.QueueReceipt, error) {
	if a.Notice.Target == nil || a.Notice.State != ports.NoticeUnknown || a.AttemptID == "" || a.Binding == "" ||
		!uuid.MatchString(*a.Notice.Target) {
		return nil, errConfig
	}
	target := *a.Notice.Target
	ok, err := q.VerifyTarget(ctx, target)
	if err != nil || !ok || ctx.Err() != nil {
		return nil, errUnavailable
	}
	res, err := q.c.Exec.Run(ctx, ports.ExecRequest{
		Role: ports.ProcessProbe, Argv: []string{q.c.Binary, "queue", "--thread", strings.ToLower(target), "--message", a.Notice.Body},
		Directory: q.c.Directory, Env: slices.Clone(q.c.Environment), NewSession: true, MaxOutputBytes: 64 << 10,
	}, ports.ExecHooks{})
	if err != nil || res.ExitCode == nil || *res.ExitCode != 0 || res.Truncated || ctx.Err() != nil {
		return nil, errUnavailable
	}
	r := &ports.QueueReceipt{AttemptID: a.AttemptID, Binding: a.Binding, Target: target}
	for _, line := range strings.Split(string(res.Stdout), "\n") {
		if !strings.Contains(line, "Queued message") {
			continue
		}
		fields := receiptLine.FindStringSubmatch(strings.TrimSpace(line))
		if len(fields) != 3 || r.MessageID != "" || !strings.EqualFold(fields[2], target) {
			return nil, errUnavailable
		}
		r.MessageID = strings.ToLower(fields[1])
	}
	if !validReceipt(a, r) {
		return nil, errors.New("queue receipt unconfirmed")
	}
	return r, nil
}

func validReceipt(a ports.NoticeAttempt, r *ports.QueueReceipt) bool {
	return r != nil && a.Notice.Target != nil && r.Target == *a.Notice.Target &&
		r.AttemptID == a.AttemptID && r.Binding == a.Binding && uuid.MatchString(r.MessageID) &&
		!strings.EqualFold(r.Target, r.MessageID)
}
