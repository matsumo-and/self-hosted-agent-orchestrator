package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/events"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/task"
)

// Execution statuses.
const (
	ExecRunning   = "running"
	ExecSucceeded = "succeeded"
	ExecFailed    = "failed"
	ExecKilled    = "killed"
	ExecOrphaned  = "orphaned"
)

// Execution is one external process run on behalf of a task.
type Execution struct {
	ID             string   `json:"id"`
	TaskID         string   `json:"task_id"`
	Attempt        int      `json:"attempt"`
	Iteration      int      `json:"iteration"`
	Phase          string   `json:"phase"`
	Kind           string   `json:"kind"`
	Status         string   `json:"status"`
	Command        string   `json:"command"`
	PID            int      `json:"pid,omitempty"`
	PGID           int      `json:"pgid,omitempty"`
	ProcStartedAt  string   `json:"-"`
	LogPath        string   `json:"-"`
	ExitCode       *int     `json:"exit_code,omitempty"`
	CostUSD        *float64 `json:"cost_usd,omitempty"`
	AgentSessionID string   `json:"agent_session_id,omitempty"`
	ErrorMessage   string   `json:"error_message,omitempty"`
	// StdoutOffset / StderrOffset are the byte offsets up to which the output
	// files have been persisted as log entries.
	StdoutOffset int64      `json:"-"`
	StderrOffset int64      `json:"-"`
	StartedAt    time.Time  `json:"started_at"`
	FinishedAt   *time.Time `json:"finished_at,omitempty"`
}

const execColumns = `id, task_id, attempt, iteration, phase, kind, status, command, pid, pgid, proc_started_at, log_path,
exit_code, cost_usd, agent_session_id, error_message, started_at, finished_at, stdout_offset, stderr_offset`

// execColumnsE is execColumns qualified with the alias "e" (kept in sync by a test).
const execColumnsE = `e.id, e.task_id, e.attempt, e.iteration, e.phase, e.kind, e.status, e.command, e.pid, e.pgid, e.proc_started_at, e.log_path, e.exit_code, e.cost_usd, e.agent_session_id, e.error_message, e.started_at, e.finished_at, e.stdout_offset, e.stderr_offset`

func scanExec(row interface{ Scan(...any) error }) (*Execution, error) {
	var e Execution
	var pid, pgid, exit sql.NullInt64
	var cost sql.NullFloat64
	var started string
	var finished sql.NullString
	err := row.Scan(&e.ID, &e.TaskID, &e.Attempt, &e.Iteration, &e.Phase, &e.Kind, &e.Status, &e.Command, &pid, &pgid,
		&e.ProcStartedAt, &e.LogPath, &exit, &cost, &e.AgentSessionID, &e.ErrorMessage, &started, &finished,
		&e.StdoutOffset, &e.StderrOffset)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	e.PID, e.PGID = int(pid.Int64), int(pgid.Int64)
	if exit.Valid {
		v := int(exit.Int64)
		e.ExitCode = &v
	}
	if cost.Valid {
		e.CostUSD = &cost.Float64
	}
	e.StartedAt, e.FinishedAt = parseTime(started), parseTimePtr(finished)
	return &e, nil
}

// CreateExecution inserts e with status running, assigning ID (if empty) and StartedAt.
func (s *Store) CreateExecution(ctx context.Context, e *Execution) error {
	if e.ID == "" {
		e.ID = NewID()
	}
	e.Status = ExecRunning
	e.StartedAt = s.now()
	_, err := s.w.ExecContext(ctx, `INSERT INTO executions (id, task_id, attempt, iteration, phase, kind, status, command, log_path, agent_session_id, started_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		e.ID, e.TaskID, e.Attempt, e.Iteration, e.Phase, e.Kind, e.Status, e.Command, e.LogPath, e.AgentSessionID, fmtTime(e.StartedAt))
	return err
}

// SetExecutionProcess records the OS identity of the started process.
func (s *Store) SetExecutionProcess(ctx context.Context, id string, pid, pgid int, procStartedAt string) error {
	res, err := s.w.ExecContext(ctx, `UPDATE executions SET pid = ?, pgid = ?, proc_started_at = ? WHERE id = ?`, pid, pgid, procStartedAt, id)
	if err != nil {
		return err
	}
	return expectOne(res)
}

// ExecutionResult is the outcome of a finished execution.
type ExecutionResult struct {
	Status         string
	ExitCode       *int
	CostUSD        *float64
	AgentSessionID string
	ErrorMessage   string
}

// FinishExecution marks a running execution finished and adds its cost to the
// task. Already-finished rows are left untouched (and their cost not re-added).
func (s *Store) FinishExecution(ctx context.Context, id string, r ExecutionResult) error {
	var exit sql.NullInt64
	if r.ExitCode != nil {
		exit = sql.NullInt64{Int64: int64(*r.ExitCode), Valid: true}
	}
	var cost sql.NullFloat64
	if r.CostUSD != nil {
		cost = sql.NullFloat64{Float64: *r.CostUSD, Valid: true}
	}
	var updated *task.Task
	err := s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE executions SET status = ?, exit_code = ?, cost_usd = ?,
		agent_session_id = CASE WHEN ? <> '' THEN ? ELSE agent_session_id END, error_message = ?, finished_at = ?
		WHERE id = ? AND status = ?`,
			r.Status, exit, cost, r.AgentSessionID, r.AgentSessionID, r.ErrorMessage, s.ts(), id, ExecRunning)
		if err != nil {
			return err
		}
		// The task's cost is added in the same transaction, and only by the call
		// that actually finished the execution, so re-reading an adopted agent's
		// result after a crash can never count its cost twice.
		if n, err := res.RowsAffected(); err != nil || n != 1 || r.CostUSD == nil || *r.CostUSD <= 0 {
			return err
		}
		var taskID string
		if err := tx.QueryRowContext(ctx, `SELECT task_id FROM executions WHERE id = ?`, id).Scan(&taskID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET cost_usd = cost_usd + ?, version = version + 1, updated_at = ? WHERE id = ?`,
			*r.CostUSD, s.ts(), taskID); err != nil {
			return err
		}
		updated, err = scanTask(tx.QueryRowContext(ctx, `SELECT `+taskColumns+` FROM tasks WHERE id = ?`, taskID))
		return err
	})
	if err == nil && updated != nil {
		s.bus.Publish(&events.TaskChanged{Task: updated})
	}
	return err
}

// ListExecutions returns a task's executions, oldest first.
func (s *Store) ListExecutions(ctx context.Context, taskID string) ([]*Execution, error) {
	return s.queryExecs(ctx, `SELECT `+execColumns+` FROM executions WHERE task_id = ? ORDER BY started_at, id`, taskID)
}

// RunningExecutions returns every execution still marked running.
func (s *Store) RunningExecutions(ctx context.Context) ([]*Execution, error) {
	return s.queryExecs(ctx, `SELECT `+execColumns+` FROM executions WHERE status = ? ORDER BY id`, ExecRunning)
}

func (s *Store) queryExecs(ctx context.Context, q string, args ...any) ([]*Execution, error) {
	rows, err := s.r.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Execution{}
	for rows.Next() {
		e, err := scanExec(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// MaxLogContent bounds a single log entry.
const MaxLogContent = 64 << 10

// NewLogEntry is a log line to persist.
type NewLogEntry struct {
	TS      time.Time
	Stream  string
	Kind    string
	Content string
	// Offset is the byte offset in the stream's output file just past the line
	// this entry came from (0 if it did not come from the file).
	Offset int64
}

// AppendLogs persists entries for an execution in one transaction and publishes
// them. The execution's per-stream offsets advance in the same transaction, so
// a line is never persisted twice when an adopted agent's log is re-read.
func (s *Store) AppendLogs(ctx context.Context, taskID, execID string, entries []NewLogEntry) error {
	if len(entries) == 0 {
		return nil
	}
	out := make([]*events.LogEntry, 0, len(entries))
	err := s.tx(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO log_entries (task_id, execution_id, ts, stream, kind, content) VALUES (?,?,?,?,?,?) RETURNING id`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, e := range entries {
			content := e.Content
			if len(content) > MaxLogContent {
				content = strings.ToValidUTF8(content[:MaxLogContent], "") + "\n…[truncated]"
			}
			var id int64
			if err := stmt.QueryRowContext(ctx, taskID, execID, fmtTime(e.TS), e.Stream, e.Kind, content).Scan(&id); err != nil {
				return err
			}
			out = append(out, &events.LogEntry{ID: id, TaskID: taskID, ExecutionID: execID, TS: e.TS, Stream: e.Stream, Kind: e.Kind, Content: content})
		}
		var outOff, errOff int64
		for _, e := range entries {
			switch e.Stream {
			case "stdout":
				outOff = max(outOff, e.Offset)
			case "stderr":
				errOff = max(errOff, e.Offset)
			}
		}
		if outOff > 0 || errOff > 0 {
			_, err := tx.ExecContext(ctx, `UPDATE executions SET stdout_offset = MAX(stdout_offset, ?), stderr_offset = MAX(stderr_offset, ?) WHERE id = ?`,
				outOff, errOff, execID)
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, e := range out {
		s.bus.Publish(e)
	}
	return nil
}

// ListLogs returns log entries of a task with id > afterID, oldest first.
func (s *Store) ListLogs(ctx context.Context, taskID string, afterID int64, limit int) ([]*events.LogEntry, error) {
	if limit <= 0 || limit > 2000 {
		limit = 500
	}
	rows, err := s.r.QueryContext(ctx, `SELECT id, task_id, execution_id, ts, stream, kind, content FROM log_entries
		WHERE task_id = ? AND id > ? ORDER BY id LIMIT ?`, taskID, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*events.LogEntry{}
	for rows.Next() {
		var e events.LogEntry
		var ts string
		if err := rows.Scan(&e.ID, &e.TaskID, &e.ExecutionID, &ts, &e.Stream, &e.Kind, &e.Content); err != nil {
			return nil, err
		}
		e.TS = parseTime(ts)
		out = append(out, &e)
	}
	return out, rows.Err()
}

// ExecutionFilter narrows ListAllExecutions.
type ExecutionFilter struct {
	Statuses []string
	Before   string // cursor: executions with id < Before (ids are time-ordered)
	Limit    int
}

// ExecutionSummary is an execution with the task it belongs to.
type ExecutionSummary struct {
	*Execution
	TaskTitle string `json:"task_title"`
	TaskState string `json:"task_state"`
}

// ValidExecStatus reports whether s is a known execution status.
func ValidExecStatus(s string) bool {
	switch s {
	case ExecRunning, ExecSucceeded, ExecFailed, ExecKilled, ExecOrphaned:
		return true
	}
	return false
}

// ListAllExecutions returns executions across all tasks, newest first.
func (s *Store) ListAllExecutions(ctx context.Context, f ExecutionFilter) ([]*ExecutionSummary, error) {
	var where []string
	var args []any
	if len(f.Statuses) > 0 {
		ph := make([]string, len(f.Statuses))
		for i, st := range f.Statuses {
			ph[i] = "?"
			args = append(args, st)
		}
		where = append(where, "e.status IN ("+strings.Join(ph, ",")+")")
	}
	if f.Before != "" {
		where = append(where, "e.id < ?")
		args = append(args, f.Before)
	}
	q := `SELECT ` + execColumnsE + `, t.title, t.state FROM executions e JOIN tasks t ON t.id = e.task_id`
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ") //nolint:gosec // G202: where holds constant fragments with "?" placeholders
	}
	if f.Limit <= 0 || f.Limit > 200 {
		f.Limit = 50
	}
	q += " ORDER BY e.id DESC LIMIT ?"
	args = append(args, f.Limit)

	rows, err := s.r.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*ExecutionSummary{}
	for rows.Next() {
		var sum ExecutionSummary
		e, err := scanExec(scanTail{rows, &sum.TaskTitle, &sum.TaskState})
		if err != nil {
			return nil, err
		}
		sum.Execution = e
		out = append(out, &sum)
	}
	return out, rows.Err()
}

// scanTail lets scanExec read a row that has extra trailing columns.
type scanTail struct {
	row          interface{ Scan(...any) error }
	tail1, tail2 *string
}

func (s scanTail) Scan(dest ...any) error { return s.row.Scan(append(dest, s.tail1, s.tail2)...) }
