package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
)

// Old receivers only poll writeback=1. A downgrade must not repeat a POST
// that crossed the send boundary without a durable receipt.
const githubAwaitingReceipt = 2

var errGitHubCommentUnknown = errors.New("GitHub comment receipt unknown")

type githubCommentReceipt struct {
	Pending       string `json:"pending,omitempty"`
	Binding       string `json:"binding,omitempty"`
	ConfirmedBody string `json:"confirmed_body,omitempty"`
}

// The public marker binds the delivery, frozen request, target and replacement
// (after a 404). Only the private journal binds the sending credential.
func (w *githubWorker) commentIntent(row *githubTaskRow, taskID, state string) (string, githubCommentReceipt, error) {
	body := githubStatusComment(taskID, state, w.recv.webBase)
	marker, err := contract.Digest([]string{"ato-comment-v1", row.key, row.fingerprint, row.fullName,
		row.repoAlias, row.subjectKind, strconv.Itoa(row.number), row.commentID, taskID, body})
	if err != nil {
		return "", githubCommentReceipt{}, err
	}
	binding, err := contract.Digest([]string{"ato-comment-writer-v1", string(marker), w.recv.writer.apiBase, w.recv.writer.token})
	if err != nil {
		return "", githubCommentReceipt{}, err
	}
	return body + "\n<!-- ato-writeback:" + string(marker) + " -->", githubCommentReceipt{Pending: state, Binding: string(binding)}, nil
}

func (w *githubWorker) recordComment(ctx context.Context, row *githubTaskRow, id string, receipt githubCommentReceipt, now time.Time) error {
	if row.receiptRaw == "" { // Existing associations keep their original policy.
		row.commentID = id
		return nil
	}
	raw, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	writeback, diagnostic := 1, ""
	if receipt.Pending != "" {
		writeback, diagnostic = githubAwaitingReceipt, errGitHubCommentUnknown.Error()
	}
	result, err := w.recv.store.db.ExecContext(ctx, `UPDATE github_tasks SET comment_id=?, comment_receipt=?, writeback=?,
		last_error=?, updated_at=? WHERE key=? AND done=0 AND comment_id=? AND comment_receipt=?`,
		id, string(raw), writeback, diagnostic, now.UnixMilli(), row.key, row.commentID, row.receiptRaw)
	if err != nil {
		return errors.New("cannot record GitHub comment receipt")
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return errors.New("GitHub comment receipt changed")
	}
	row.commentID, row.receipt, row.receiptRaw = id, receipt, string(raw)
	return nil
}

func (w *githubWorker) applyComment(ctx context.Context, row *githubTaskRow, taskID, state string, now time.Time) error {
	writer := w.recv.writer
	body := githubStatusComment(taskID, state, w.recv.webBase)
	confirmed := githubCommentReceipt{ConfirmedBody: string(contract.SHA256([]byte(body)))}
	if pending := row.receipt.Pending; pending != "" {
		original, intent, err := w.commentIntent(row, taskID, pending)
		if err != nil || intent != row.receipt {
			return errGitHubCommentUnknown
		}
		id, err := writer.findComment(ctx, row.fullName, row.number, original)
		if err != nil || id == row.commentID {
			return errGitHubCommentUnknown
		}
		previous := githubStatusComment(taskID, pending, w.recv.webBase)
		if err := w.recordComment(ctx, row, id, githubCommentReceipt{ConfirmedBody: string(contract.SHA256([]byte(previous)))}, now); err != nil {
			return err
		}
	}
	if row.commentID != "" {
		if row.receipt == confirmed {
			return nil // A later step, such as adding a label, failed.
		}
		err := writer.editComment(ctx, row.fullName, row.commentID, body)
		if err == nil {
			return w.recordComment(ctx, row, row.commentID, confirmed, now)
		}
		var failure *githubWriteError
		if !errors.As(err, &failure) || failure.Status != http.StatusNotFound {
			return err
		}
	}
	if row.receiptRaw != "" {
		marked, intent, err := w.commentIntent(row, taskID, state)
		if err != nil {
			return err
		}
		if err := w.recordComment(ctx, row, row.commentID, intent, now); err != nil {
			return err
		}
		body = marked
	}
	id, err := writer.createComment(ctx, row.fullName, row.number, body)
	if err != nil {
		var failure *githubWriteError
		// Only an explicit rejection can clear an unacknowledged send.
		if row.receipt.Pending != "" && errors.As(err, &failure) && (failure.Permanent || failure.Status == http.StatusTooManyRequests) {
			if saveErr := w.recordComment(ctx, row, row.commentID, githubCommentReceipt{}, now); saveErr != nil {
				return saveErr
			}
		}
		return err
	}
	return w.recordComment(ctx, row, id, confirmed, now)
}

type githubCommentObservation struct {
	ID       int64  `json:"id"`
	IssueURL string `json:"issue_url"`
	Body     string `json:"body"`
	User     struct {
		ID int64 `json:"id"`
	} `json:"user"`
}

// Query the original API only. Neither the webhook payload nor Link targets
// supply request URLs. A token without a verifiable user cannot adopt a comment.
func (c *githubWriter) findComment(ctx context.Context, fullName string, number int, body string) (string, error) {
	var publisher struct {
		ID int64 `json:"id"`
	}
	if err := c.do(ctx, http.MethodGet, "/user", nil, &publisher); err != nil || publisher.ID <= 0 {
		return "", errGitHubCommentUnknown
	}
	issue := githubIssuePath(fullName, number)
	match := ""
	var previous int64
	var pages githubCommentPages
	for page := 1; ; page++ {
		var comments []githubCommentObservation
		path := issue + "/comments?per_page=30&page=" + strconv.Itoa(page)
		headers, err := c.request(ctx, http.MethodGet, path, nil, &comments)
		if err != nil || comments == nil || len(comments) > 30 {
			return "", errGitHubCommentUnknown
		}
		for _, comment := range comments {
			// GitHub returns issue comments in increasing ID order.
			if comment.ID <= previous || !strings.EqualFold(comment.IssueURL, c.apiBase+issue) {
				return "", errGitHubCommentUnknown
			}
			previous = comment.ID
			if comment.Body == body && comment.User.ID <= 0 {
				return "", errGitHubCommentUnknown
			}
			if comment.Body == body && comment.User.ID == publisher.ID {
				if match != "" {
					return "", errGitHubCommentUnknown
				}
				match = strconv.FormatInt(comment.ID, 10)
			}
		}
		more, err := pages.next(headers.Values("Link"), page, len(comments))
		if err != nil {
			return "", errGitHubCommentUnknown
		}
		if !more {
			break
		}
	}
	if !githubNumberRE.MatchString(match) {
		return "", errGitHubCommentUnknown
	}
	return match, nil
}

// A short response cannot end the scan if an earlier response promised
// more pages. Forgetting that promise could make two matches look unique.
type githubCommentPages struct {
	last     int
	promised bool
}

func (p *githubCommentPages) next(links []string, page, count int) (bool, error) {
	more, last := false, 0
	for _, header := range links {
		for link := range strings.SplitSeq(header, ",") {
			target, rel, ok := strings.Cut(strings.TrimSpace(link), ";")
			if !ok || !strings.HasPrefix(target, "<") || !strings.HasSuffix(target, ">") {
				return false, errGitHubCommentUnknown
			}
			u, err := url.Parse(target[1 : len(target)-1])
			if err != nil {
				return false, errGitHubCommentUnknown
			}
			pages := u.Query()["page"]
			if len(pages) != 1 {
				return false, errGitHubCommentUnknown
			}
			number, err := strconv.Atoi(pages[0])
			if err != nil || number <= 0 {
				return false, errGitHubCommentUnknown
			}
			switch strings.TrimSpace(rel) {
			case `rel="next"`:
				if more || number != page+1 {
					return false, errGitHubCommentUnknown
				}
				more = true
			case `rel="last"`:
				if last != 0 || number < page {
					return false, errGitHubCommentUnknown
				}
				last = number
			case `rel="prev"`, `rel="first"`:
			default:
				return false, errGitHubCommentUnknown
			}
		}
	}
	if last != 0 {
		if p.last != 0 && last != p.last {
			return false, errGitHubCommentUnknown
		}
		p.last = last
	}
	if count == 0 && (p.promised || more) || p.last != 0 && (page > p.last || more != (page < p.last)) {
		return false, errGitHubCommentUnknown
	}
	p.promised = more
	// A full unadvertised page may still have a successor.
	return more || p.last == 0 && count == 30, nil
}
