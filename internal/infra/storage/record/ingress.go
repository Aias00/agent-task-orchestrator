package record

import (
	"context"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

const IngressFields = `seq,id,transport,operation,principal,authority,repo,task,run,command,logical,outcome,reason,duplicate,started,finished`

func IngressQuota(principal ports.PrincipalID) (limit, retained int, attributed bool) {
	if principal == "" {
		return 60, 1000, false
	}
	return 300, 20000, true
}

// ScanIngress reads the common row layout with database-specific time targets.
func ScanIngress(row interface{ Scan(...any) error }, a *ports.IngressAttempt, start, finish any) error {
	return row.Scan(&a.Cursor, &a.ID, &a.Transport, &a.Operation, &a.Principal, &a.Authority, &a.Repository, &a.TaskID,
		&a.RunID, &a.CommandID, &a.LogicalID, &a.Outcome, &a.Reason, &a.Duplicate, start, finish)
}

type IngressLedger struct {
	Postgres bool
	Run      func(context.Context, bool, func(NotificationQuery) error) error
	Scan     func(interface{ Scan(...any) error }) (ports.IngressAttempt, error)
}

func (l IngressLedger) FinishIngress(ctx context.Context, a ports.IngressAttempt) error {
	return l.Run(ctx, true, func(q NotificationQuery) error {
		query := `UPDATE lifecycle_ingress SET repo=?,task=?,run=?,command=?,logical=?,outcome=?,reason=?,duplicate=?,finished=?
			WHERE id=? AND principal=? AND authority=? AND outcome='pending'`
		args := []any{a.Repository, a.TaskID, a.RunID, a.CommandID, a.LogicalID, a.Outcome, a.Reason, a.Duplicate,
			Now(), a.ID, a.Principal, a.Authority}
		if l.Postgres {
			query = strings.Replace(query, "finished=?", "finished=clock_timestamp()", 1)
			args = append(args[:8], args[9:]...)
		}
		if n, err := q.Exec(query, args...); err != nil {
			return err
		} else if n == 0 {
			return Error(ports.ErrNotFound)
		}
		return nil
	})
}

func (l IngressLedger) ReadIngress(ctx context.Context, id string) (a ports.IngressAttempt, err error) {
	err = l.Run(ctx, false, func(q NotificationQuery) error {
		a, err = l.Scan(q.Row("SELECT "+IngressFields+" FROM lifecycle_ingress WHERE id=?", id))
		return err
	})
	return
}

func (l IngressLedger) TaskIngress(ctx context.Context, tasks []ports.TaskID, principal ports.PrincipalID, authority ports.Authority, cursor int64, limit int) (out []ports.IngressAttempt, err error) {
	if len(tasks) == 0 || len(tasks) > 256 || cursor < 0 || limit < 1 || limit > 101 {
		return nil, Error(ports.ErrUsage)
	}
	filter, taskArg := "task IN (SELECT value FROM json_each(?))", any(nil)
	if l.Postgres {
		ids := make([]string, len(tasks))
		for i, task := range tasks {
			ids[i] = string(task)
		}
		filter, taskArg = "task=ANY(?)", ids
	} else {
		doc, err := JSON(tasks)
		if err != nil {
			return nil, err
		}
		taskArg = string(doc)
	}
	query := "SELECT " + IngressFields + " FROM lifecycle_ingress WHERE " + filter +
		" AND seq>? AND principal<>'' AND (?='' OR principal=?) AND authority=? AND outcome<>'rejected' ORDER BY seq LIMIT ?"
	err = l.Run(ctx, false, func(q NotificationQuery) error {
		return q.Rows(query, []any{taskArg, cursor, principal, principal, authority, limit}, func(rows NotificationRows) error {
			for rows.Next() {
				a, err := l.Scan(rows)
				if err != nil {
					return err
				}
				out = append(out, a)
			}
			return rows.Err()
		})
	})
	return
}
