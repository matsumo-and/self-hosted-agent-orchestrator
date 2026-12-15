package store

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/events"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/task"
)

// StderrPath is the stderr file that belongs to an agent execution's stdout
// log (*.ndjson). Other executions (setup/verify) write one combined file and
// have none: "" is returned.
func StderrPath(logPath string) string {
	if !strings.HasSuffix(logPath, ".ndjson") {
		return ""
	}
	return strings.TrimSuffix(logPath, ".ndjson") + ".stderr.log"
}

// PurgedLogs is what PurgeLogs removed from the database for one task: the
// raw output files of its executions, which the caller deletes from disk.
type PurgedLogs struct {
	TaskID string
	Files  []string
}

// PurgeLogs deletes the log entries of up to limit tasks that reached a
// terminal state before cutoff and still have logs, clears their executions'
// log paths and marks the tasks. Everything happens in one transaction, so a
// retry cannot slip in between: the returned files all belong to executions
// that had finished, never to a new attempt's live log.
func (s *Store) PurgeLogs(ctx context.Context, cutoff time.Time, limit int) ([]PurgedLogs, error) {
	// The states task.State.Terminal reports true for.
	terminal := []any{string(task.Completed), string(task.Failed), string(task.Cancelled)}
	var out []PurgedLogs
	var changed []*task.Task
	err := s.tx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT t.id FROM tasks t
			WHERE t.state IN (?, ?, ?) AND t.finished_at IS NOT NULL AND t.finished_at < ?
			-- An execution still marked running (its finish failed to record)
			-- keeps the whole task out: purging it would never make progress.
			AND NOT EXISTS (SELECT 1 FROM executions r WHERE r.task_id = t.id AND r.status = 'running')
			AND (EXISTS (SELECT 1 FROM executions e WHERE e.task_id = t.id AND e.log_path <> '')
			  OR EXISTS (SELECT 1 FROM log_entries l WHERE l.task_id = t.id))
			ORDER BY t.finished_at LIMIT ?`, append(terminal, fmtTime(cutoff), limit)...)
		if err != nil {
			return err
		}
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		if err := rows.Close(); err != nil {
			return err
		}

		now := s.ts()
		for _, id := range ids {
			p := PurgedLogs{TaskID: id}
			frows, err := tx.QueryContext(ctx, `SELECT log_path FROM executions WHERE task_id = ? AND log_path <> '' AND status <> ?`, id, ExecRunning)
			if err != nil {
				return err
			}
			for frows.Next() {
				var lp string
				if err := frows.Scan(&lp); err != nil {
					_ = frows.Close()
					return err
				}
				p.Files = append(p.Files, lp)
				if se := StderrPath(lp); se != "" {
					p.Files = append(p.Files, se)
				}
			}
			if err := frows.Close(); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM log_entries WHERE task_id = ?`, id); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE executions SET log_path = '' WHERE task_id = ? AND status <> ?`, id, ExecRunning); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE tasks SET logs_purged_at = ?, version = version + 1, updated_at = ? WHERE id = ?`, now, now, id); err != nil {
				return err
			}
			t, err := scanTask(tx.QueryRowContext(ctx, `SELECT `+taskColumns+` FROM tasks WHERE id = ?`, id))
			if err != nil {
				return err
			}
			changed = append(changed, t)
			out = append(out, p)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, t := range changed {
		s.bus.Publish(&events.TaskChanged{Task: t})
	}
	return out, nil
}
