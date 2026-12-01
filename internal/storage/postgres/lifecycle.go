package postgres

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/jackc/pgx/v5"
)

const streamFields = "id,task,parent,local_task,source,node,instance,generation,ack,poll_epoch,pruned_through,status,observed_at"

func scanStream(row pgx.Row, cluster ports.ClusterID) (s ports.LifecycleStream, err error) {
	s.Node.Cluster = cluster
	err = row.Scan(&s.ID, &s.TaskID, &s.ParentID, &s.LocalTask, &s.Source, &s.Node.Node, &s.Node.Instance, &s.Generation,
		&s.Cursor, &s.PollEpoch, &s.PrunedThrough, &s.State, &s.ObservedAt)
	return
}

func registerLifecycleStream(ctx context.Context, tx pgx.Tx, s ports.LifecycleStream) error {
	if s.Node.Instance == "" {
		return record.Error(ports.ErrNodeIdentityMismatch)
	}
	_, err := tx.Exec(ctx, `INSERT INTO ato_cluster.lifecycle_stream AS prior(task,parent,local_task,node,instance,generation,source)
		VALUES($1,$2,$3,$4,$5,$6,'runtime'),($1,$2,$3,$4,$5,$6,'journal')
		ON CONFLICT(task,node,instance,local_task,source) DO UPDATE SET
			generation=EXCLUDED.generation, poll_epoch=prior.poll_epoch+1, next_poll=clock_timestamp(), status='pending'
		WHERE prior.generation<EXCLUDED.generation`,
		s.TaskID, s.ParentID, s.LocalTask, s.Node.Node, s.Node.Instance, s.Generation)
	return err
}

func (s *Store) TrackLifecycleMember(ctx context.Context, f ports.ParentFence, node ports.NodeBinding) error {
	if !s.lifecycle {
		return nil
	}
	return s.tx(ctx, false, true, func(tx pgx.Tx) error {
		p, err := s.parentFence(ctx, tx, f, true)
		if err != nil {
			return err
		}
		if err = s.verifyParentNode(ctx, tx, p, f.ChildName, node); err != nil {
			return err
		}
		ch, err := p.Child(f.ChildName)
		if err != nil {
			return err
		}
		assigned, err := parentPlacement(p, f.ChildName, false)
		if err != nil {
			return err
		}
		if assigned != node.Node || ch.Generation != f.Generation || !record.Equal(ch.RunID, f.RunID) ||
			ch.State != "launching" && ch.State != "resuming" {
			return record.Error(ports.ErrStaleRequest)
		}
		return registerLifecycleStream(ctx, tx, ports.LifecycleStream{TaskID: ch.Task.ID, ParentID: &f.ParentID,
			LocalTask: ch.Task.ID, Node: node, Generation: ch.Generation})
	})
}

func (s *Store) ClaimLifecycleStream(ctx context.Context) (out *ports.LifecycleStream, err error) {
	if !s.lifecycle {
		return nil, nil
	}
	err = s.tx(ctx, false, true, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `UPDATE ato_cluster.lifecycle_stream SET next_poll=clock_timestamp()+interval '1 minute',poll_epoch=poll_epoch+1
			WHERE id=(SELECT id FROM ato_cluster.lifecycle_stream WHERE next_poll<=clock_timestamp()
				ORDER BY next_poll,id LIMIT 1 FOR UPDATE SKIP LOCKED)
			RETURNING `+streamFields)
		v, e := scanStream(row, s.Cluster)
		if errors.Is(e, pgx.ErrNoRows) {
			return nil
		}
		if e == nil {
			out = &v
		}
		return e
	})
	return
}

func sameStream(a, b ports.LifecycleStream) bool {
	return a.ID == b.ID && a.TaskID == b.TaskID && a.Node == b.Node && a.LocalTask == b.LocalTask && a.Source == b.Source &&
		a.Generation == b.Generation && record.Equal(a.ParentID, b.ParentID) && a.PollEpoch == b.PollEpoch && a.Cursor == b.Cursor
}

func (s *Store) VerifyLifecycleStream(ctx context.Context, claimed ports.LifecycleStream) error {
	return s.tx(ctx, true, true, func(tx pgx.Tx) error {
		actual, err := scanStream(tx.QueryRow(ctx, "SELECT "+streamFields+" FROM ato_cluster.lifecycle_stream WHERE id=$1", claimed.ID), s.Cluster)
		if err != nil {
			return err
		}
		if !sameStream(actual, claimed) || claimed.PollEpoch < 1 {
			return record.Error(ports.ErrStaleRequest)
		}
		if s.NodeTokenSHA != "" {
			var token ports.SHA256
			if err := tx.QueryRow(ctx, `SELECT COALESCE(policy->'nodes'->$1::text->>'token_sha256','')
				FROM ato_cluster.meta WHERE singleton`, claimed.Node.Node).Scan(&token); err != nil {
				return err
			}
			if subtle.ConstantTimeCompare([]byte(token), []byte(s.NodeTokenSHA)) != 1 {
				return record.Error(ports.ErrForbidden)
			}
		}
		return nil
	})
}

func validateLifecyclePage(stream ports.LifecycleStream, page ports.LifecycleNodePage) error {
	if len(page.Entries) > 100 || !page.Present && (len(page.Entries) != 0 || page.Next != nil || page.Idle || page.Unresolved) || page.Idle && page.Unresolved {
		return record.Error(ports.ErrInvalidEvidence)
	}
	prefix := "sqlite"
	if stream.Source == "journal" {
		prefix = "journal"
	}
	prior := stream.Cursor
	for _, e := range page.Entries {
		if e.TaskID != stream.LocalTask || e.Cursor <= prior ||
			e.EventID != fmt.Sprintf("%s:%s:%d", prefix, stream.LocalTask, e.Cursor) ||
			e.RunID != nil && !contract.ValidID(string(*e.RunID), "run") ||
			e.CommandID != "" && !contract.ValidID(string(e.CommandID), "command") {
			return record.Error(ports.ErrInvalidEvidence)
		}
		prior = e.Cursor
	}
	if page.Next != nil && (len(page.Entries) == 0 || *page.Next != prior) {
		return record.Error(ports.ErrInvalidEvidence)
	}
	return nil
}

func (s *Store) FinishLifecycleStream(ctx context.Context, stream ports.LifecycleStream, page *ports.LifecycleNodePage) error {
	if page != nil {
		if err := validateLifecyclePage(stream, *page); err != nil {
			return err
		}
	}
	return s.tx(ctx, false, true, func(tx pgx.Tx) error {
		current, err := scanStream(tx.QueryRow(ctx, "SELECT "+streamFields+" FROM ato_cluster.lifecycle_stream WHERE id=$1 FOR UPDATE", stream.ID), s.Cluster)
		if err != nil {
			return err
		}
		if !sameStream(current, stream) {
			return record.Error(ports.ErrStaleRequest)
		}
		state, delay := "unknown", 30
		cursor := stream.Cursor
		if page != nil {
			state, delay = "not_reported", 30
			switch {
			case page.Present && page.Next != nil:
				state, delay = "pending", 0
			case page.Present && page.Unresolved:
				state, delay = "unresolved", 5
			case page.Present && cursor == 0 && len(page.Entries) == 0:
				state = "not_reported"
			case page.Present && page.Idle:
				state, delay = "observed_idle", 120
			case page.Present:
				state, delay = "observed", 5
			case stream.Cursor > 0:
				state = "unknown"
			default:
				state = "absent"
			}
			for _, e := range page.Entries {
				facts, err := json.Marshal(e.Facts)
				if err != nil || len(facts) > 4096 {
					return record.Error(ports.ErrInvalidEvidence)
				}
				if stream.Source == "journal" {
					if e.Kind != "node_command" {
						return record.Error(ports.ErrInvalidEvidence)
					}
					switch e.State {
					case "reserved", "prepared", "recorded", "not_issued":
					default:
						return record.Error(ports.ErrInvalidEvidence)
					}
				} else {
					e.State = ""
				}
				e.Kind, e.Facts = record.LifecycleFacts(e.Kind, string(facts))
				e.EventID = fmt.Sprintf("node:%d:%d", stream.ID, e.Cursor)
				e.TaskID = stream.TaskID
				doc, err := json.Marshal(e)
				if err != nil || len(doc) > 4096 {
					return record.Error(ports.ErrInvalidEvidence)
				}
				if _, err := tx.Exec(ctx, `INSERT INTO ato_cluster.lifecycle_node_event(stream,cursor,task,run,command,event)
					VALUES($1,$2,$3,$4,$5,$6) ON CONFLICT (stream,cursor) DO NOTHING`, stream.ID, e.Cursor, e.TaskID, e.RunID, e.CommandID, doc); err != nil {
					return err
				}
				cursor = e.Cursor
			}
		}
		if err := changed(ctx, tx, ports.ErrStaleRequest, `UPDATE ato_cluster.lifecycle_stream SET ack=$1,status=$2,poll_epoch=poll_epoch+1,
			observed_at=CASE WHEN $3 THEN clock_timestamp() ELSE observed_at END,
			next_poll=clock_timestamp()+make_interval(secs => $4::double precision),
			pruned_through=GREATEST(pruned_through,COALESCE((SELECT cursor FROM ato_cluster.lifecycle_node_event
				WHERE stream=$5 ORDER BY cursor DESC LIMIT 1 OFFSET 20000),0))
			WHERE id=$5 AND poll_epoch=$6`, cursor, state, page != nil, float64(delay), stream.ID, stream.PollEpoch); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `DELETE FROM ato_cluster.lifecycle_node_event WHERE stream=$1 AND cursor<=
			(SELECT pruned_through FROM ato_cluster.lifecycle_stream WHERE id=$1)`, stream.ID)
		return err
	})
}

func (s *Store) LifecycleStreams(ctx context.Context, id ports.TaskID, cursor int64, limit int) (out []ports.LifecycleStream, err error) {
	err = s.tx(ctx, true, true, func(tx pgx.Tx) error {
		rows, e := tx.Query(ctx, "SELECT "+streamFields+" FROM ato_cluster.lifecycle_stream WHERE (task=$1 OR parent=$1) AND id>$2 ORDER BY id LIMIT $3", id, cursor, limit)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			v, e := scanStream(rows, s.Cluster)
			if e != nil {
				return e
			}
			v.PollEpoch = 0
			out = append(out, v)
		}
		return rows.Err()
	})
	return
}

func (s *Store) LifecycleNodeEvents(ctx context.Context, stream int64, run *ports.RunID, cursor int64, limit int) (out ports.LifecyclePage, err error) {
	out.Entries = []ports.LifecycleEntry{}
	err = s.tx(ctx, true, true, func(tx pgx.Tx) error {
		rows, e := tx.Query(ctx, `SELECT event FROM ato_cluster.lifecycle_node_event
			WHERE stream=$1 AND cursor>$2 AND ($3::text IS NULL OR run=$3) ORDER BY cursor LIMIT $4`, stream, cursor, run, limit+1)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			if len(out.Entries) == limit {
				next := out.Entries[limit-1].Cursor
				out.Next = &next
				break
			}
			var entry ports.LifecycleEntry
			if e := rows.Scan(&entry); e != nil {
				return e
			}
			out.Entries = append(out.Entries, entry)
		}
		return rows.Err()
	})
	return
}

func (s *Store) traceDAG(ctx context.Context, tx pgx.Tx, id ports.TaskID, entries []ports.LifecycleEntry) error {
	if len(entries) == 0 {
		return nil
	}
	return s.lifecycleWrite(ctx, tx, func(t pgx.Tx) error {
		for _, e := range entries {
			facts, err := json.Marshal(e.Facts)
			if err != nil {
				return err
			}
			if _, err := t.Exec(ctx, `INSERT INTO ato_cluster.lifecycle_dag(parent,task,run,command,kind,state,facts) VALUES($1,$2,$3,$4,$5,$6,$7)`,
				id, e.TaskID, e.RunID, e.CommandID, e.Kind, e.State, facts); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) LifecycleParent(ctx context.Context, parent, member ports.TaskID, run *ports.RunID, cursor int64, limit int) (out ports.LifecyclePage, err error) {
	out.Entries = []ports.LifecycleEntry{}
	err = s.tx(ctx, true, true, func(tx pgx.Tx) error {
		rows, e := tx.Query(ctx, `SELECT seq,task,run,command,kind,state,facts,at FROM ato_cluster.lifecycle_dag
			WHERE parent=$1 AND seq>$2 AND ($3='' OR task=$3) AND ($4::text IS NULL OR run=$4) ORDER BY seq LIMIT $5`,
			parent, cursor, member, run, limit+1)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			if len(out.Entries) == limit {
				next := out.Entries[limit-1].Cursor
				out.Next = &next
				break
			}
			var entry ports.LifecycleEntry
			if e := rows.Scan(&entry.Cursor, &entry.TaskID, &entry.RunID, &entry.CommandID, &entry.Kind, &entry.State, &entry.Facts, &entry.At); e != nil {
				return e
			}
			entry.EventID = fmt.Sprintf("authority:%s:%d", parent, entry.Cursor)
			out.Entries = append(out.Entries, entry)
		}
		return rows.Err()
	})
	return
}

func (s *Store) LifecycleRunTask(ctx context.Context, run ports.RunID) (out ports.TaskID, err error) {
	err = s.tx(ctx, true, true, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT task FROM ato_cluster.lifecycle_node_event WHERE run=$1
			UNION SELECT task FROM ato_cluster.lifecycle_dag WHERE run=$1 LIMIT 2`, run)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			if out != "" {
				return record.Error(ports.ErrInvalidEvidence)
			}
			if err := rows.Scan(&out); err != nil {
				return err
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if out == "" {
			return record.Error(ports.ErrNotFound)
		}
		return nil
	})
	return
}

func (s *Store) registerLifecycleDAGLaunches(ctx context.Context, tx pgx.Tx, p clusterParent, before, after ports.ParentSnapshot) error {
	for _, entry := range record.ParentTrace(before, after) {
		if entry.Kind != "member_checkpoint" || entry.State != "launching" && entry.State != "resuming" {
			continue
		}
		if err := s.lifecycleWrite(ctx, tx, func(t pgx.Tx) error {
			var ch ports.ChildSnapshot
			for _, member := range after.Children {
				if member.Task.ID == entry.TaskID {
					ch = member
					break
				}
			}
			if after.Final.Task.ID == entry.TaskID {
				ch = after.Final
			}
			nodeID, err := parentPlacement(p, ch.Task.ChildName, false)
			if err != nil {
				return err
			}
			node := ports.NodeBinding{Cluster: s.Cluster, Node: nodeID}
			if err = t.QueryRow(ctx, "SELECT COALESCE(instance_id,'') FROM ato_cluster.nodes WHERE node_id=$1", nodeID).Scan(&node.Instance); err != nil {
				return err
			}
			if err = s.verifyParentNode(ctx, t, p, ch.Task.ChildName, node); err != nil {
				return err
			}
			return registerLifecycleStream(ctx, t, ports.LifecycleStream{TaskID: ch.Task.ID, ParentID: &p.Task.ID,
				LocalTask: ch.Task.ID, Node: node, Generation: ch.Generation})
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) LifecycleStream(ctx context.Context, task ports.TaskID, id int64) (out ports.LifecycleStream, err error) {
	err = s.tx(ctx, true, true, func(tx pgx.Tx) error {
		out, err = scanStream(tx.QueryRow(ctx, "SELECT "+streamFields+" FROM ato_cluster.lifecycle_stream WHERE id=$1 AND (task=$2 OR parent=$2)", id, task), s.Cluster)
		out.PollEpoch = 0
		return err
	})
	return
}

func (s *Store) LifecycleCommandRun(ctx context.Context, task ports.TaskID, command ports.CommandID) (out ports.RunID, err error) {
	err = s.tx(ctx, true, true, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT DISTINCT run FROM ato_cluster.lifecycle_node_event
			WHERE task=$1 AND command=$2 AND run IS NOT NULL LIMIT 2`, task, command)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			if out != "" {
				return record.Error(ports.ErrInvalidEvidence)
			}
			if err := rows.Scan(&out); err != nil {
				return err
			}
		}
		return rows.Err()
	})
	return
}
