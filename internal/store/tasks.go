package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/events"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/task"
)

const taskColumns = `id, title, instruction, repository_id, runtime, state, priority, source, base_branch,
branch, worktree_path, pr_url, attempt, iteration, max_iterations, timeout_sec, budget_usd, cost_usd,
agent_session_id, error_code, error_message, cancel_requested, version, created_at, started_at, finished_at, updated_at,
research, plan, logs_purged_at, commit_sha, worktree_removed_at, source_ref`

func scanTask(row interface{ Scan(...any) error }) (*task.Task, error) {
	var t task.Task
	var state, errCode, created, updated string
	var started, finished, purged, wtRemoved sql.NullString
	err := row.Scan(&t.ID, &t.Title, &t.Instruction, &t.RepositoryID, &t.Runtime, &state, &t.Priority, &t.Source, &t.BaseBranch,
		&t.Branch, &t.WorktreePath, &t.PRURL, &t.Attempt, &t.Iteration, &t.MaxIterations, &t.TimeoutSec, &t.BudgetUSD, &t.CostUSD,
		&t.AgentSessionID, &errCode, &t.ErrorMessage, &t.CancelRequested, &t.Version, &created, &started, &finished, &updated,
		&t.Research, &t.Plan, &purged, &t.CommitSHA, &wtRemoved, &t.SourceRef)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	t.State, t.ErrorCode = task.State(state), task.ErrorCode(errCode)
	t.CreatedAt, t.UpdatedAt = parseTime(created), parseTime(updated)
	t.StartedAt, t.FinishedAt, t.LogsPurgedAt = parseTimePtr(started), parseTimePtr(finished), parseTimePtr(purged)
	t.WorktreeRemovedAt = parseTimePtr(wtRemoved)
	return &t, nil
}

// Actor identifies who caused a change (stored in task_events).
const (
	ActorSystem   = "system"
	ActorRecovery = "recovery"
	ActorUser     = "user"
)

// CreateTask inserts t in PENDING state and records a "created" event.
func (s *Store) CreateTask(ctx context.Context, t *task.Task, actor string) error {
	t.ID = NewID()
	t.State = task.Pending
	t.Attempt = 1
	now := s.now()
	t.CreatedAt, t.UpdatedAt = now, now
	err := s.tx(ctx, func(tx *sql.Tx) error { return insertTask(ctx, tx, t, actor) })
	if err != nil {
		return err
	}
	s.bus.Publish(&events.TaskChanged{Task: t})
	return nil
}

// insertTask inserts t (ID, state, attempt and times already set) and its
// "created" event.
func insertTask(ctx context.Context, tx *sql.Tx, t *task.Task, actor string) error {
	now := fmtTime(t.CreatedAt)
	_, err := tx.ExecContext(ctx, `INSERT INTO tasks (id, title, instruction, repository_id, runtime, state, priority, source,
		base_branch, attempt, max_iterations, timeout_sec, budget_usd, research, created_at, updated_at, source_ref)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		t.ID, t.Title, t.Instruction, t.RepositoryID, t.Runtime, string(t.State), t.Priority, t.Source,
		t.BaseBranch, t.Attempt, t.MaxIterations, t.TimeoutSec, t.BudgetUSD, t.Research, now, now, t.SourceRef)
	if err != nil {
		return mapConstraint(err)
	}
	return insertEvent(ctx, tx, t.ID, now, "created", "", string(task.Pending), actor, "", nil)
}

// GetTask returns a task by id.
func (s *Store) GetTask(ctx context.Context, id string) (*task.Task, error) {
	return scanTask(s.r.QueryRowContext(ctx, `SELECT `+taskColumns+` FROM tasks WHERE id = ?`, id))
}

// TaskFilter narrows ListTasks.
type TaskFilter struct {
	States       []task.State
	RepositoryID string
	Before       string // cursor: return tasks with id < Before
	Limit        int
}

// ListTasks returns tasks newest first.
func (s *Store) ListTasks(ctx context.Context, f TaskFilter) ([]*task.Task, error) {
	var where []string
	var args []any
	if len(f.States) > 0 {
		ph := make([]string, len(f.States))
		for i, st := range f.States {
			ph[i] = "?"
			args = append(args, string(st))
		}
		where = append(where, "state IN ("+strings.Join(ph, ",")+")")
	}
	if f.RepositoryID != "" {
		where = append(where, "repository_id = ?")
		args = append(args, f.RepositoryID)
	}
	if f.Before != "" {
		where = append(where, "id < ?")
		args = append(args, f.Before)
	}
	q := `SELECT ` + taskColumns + ` FROM tasks`
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	if f.Limit <= 0 || f.Limit > 200 {
		f.Limit = 50
	}
	q += " ORDER BY id DESC LIMIT ?"
	args = append(args, f.Limit)
	return s.queryTasks(ctx, q, args...)
}

// PendingTasks returns queued tasks in scheduling order.
func (s *Store) PendingTasks(ctx context.Context, limit int) ([]*task.Task, error) {
	return s.PendingTasksPage(ctx, limit, 0)
}

// PendingTasksPage is PendingTasks skipping the first offset tasks of the queue.
func (s *Store) PendingTasksPage(ctx context.Context, limit, offset int) ([]*task.Task, error) {
	return s.queryTasks(ctx, `SELECT `+taskColumns+` FROM tasks WHERE state = ? ORDER BY priority DESC, id ASC LIMIT ? OFFSET ?`,
		string(task.Pending), limit, offset)
}

// UnfinishedTasks returns tasks whose state claims a worker is (or should be) running them.
func (s *Store) UnfinishedTasks(ctx context.Context) ([]*task.Task, error) {
	var ph []string
	var args []any
	for _, st := range task.AllStates {
		if st.Active() || st == task.WaitingApproval {
			ph = append(ph, "?")
			args = append(args, string(st))
		}
	}
	return s.queryTasks(ctx, `SELECT `+taskColumns+` FROM tasks WHERE state IN (`+strings.Join(ph, ",")+`) ORDER BY id`, args...)
}

func (s *Store) queryTasks(ctx context.Context, q string, args ...any) ([]*task.Task, error) {
	rows, err := s.r.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*task.Task{}
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// Transition describes a state change.
type Transition struct {
	From, To     task.State
	Actor        string
	Message      string
	ErrorCode    task.ErrorCode // set when moving to FAILED
	ErrorMessage string
	// Decision, when set, records an approval decision on the task's current
	// attempt and commit in the same transaction.
	Decision *Decision
}

// TransitionTask atomically moves a task from tr.From to tr.To, enforcing the state
// machine and optimistic locking on the current state. It appends a state_changed
// event in the same transaction and publishes it after commit.
//
// Side effects by target state:
//   - active state from PENDING: started_at is set
//   - terminal state: finished_at is set
//   - PENDING (retry): attempt+1, iteration/error/cancel flag/branch/worktree/session reset
//   - VERIFYING -> IMPLEMENTING (feedback): iteration+1
//
// Returns ErrConflict if the task is no longer in tr.From.
func (s *Store) TransitionTask(ctx context.Context, id string, tr Transition) (*task.Task, error) {
	if err := task.CheckTransition(tr.From, tr.To); err != nil {
		return nil, err
	}
	now := fmtTime(s.now())
	set := []string{"state = ?", "version = version + 1", "updated_at = ?"}
	args := []any{string(tr.To), now}

	switch {
	case tr.To == task.Pending:
		set = append(set, "attempt = attempt + 1", "iteration = 0", "error_code = ''", "error_message = ''",
			"cancel_requested = 0", "started_at = NULL", "finished_at = NULL",
			"branch = ''", "worktree_path = ''", "agent_session_id = ''", "plan = ''",
			"commit_sha = ''", "pr_url = ''", "worktree_removed_at = NULL")
	case tr.To.Terminal():
		set = append(set, "finished_at = ?")
		args = append(args, now)
	case tr.From == task.Pending && tr.To.Active():
		set = append(set, "started_at = ?")
		args = append(args, now)
	case tr.From == task.Verifying && tr.To == task.Implementing:
		set = append(set, "iteration = iteration + 1") // a feedback round
	}
	if tr.ErrorCode != "" {
		set = append(set, "error_code = ?", "error_message = ?")
		args = append(args, string(tr.ErrorCode), tr.ErrorMessage)
	}
	args = append(args, id, string(tr.From))

	var out *task.Task
	err := s.tx(ctx, func(tx *sql.Tx) error {
		// set only contains constant column fragments; all values are bound parameters.
		res, err := tx.ExecContext(ctx, `UPDATE tasks SET `+strings.Join(set, ", ")+` WHERE id = ? AND state = ?`, args...) //nolint:gosec // G202
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			var cur string
			switch err := tx.QueryRowContext(ctx, `SELECT state FROM tasks WHERE id = ?`, id).Scan(&cur); {
			case errors.Is(err, sql.ErrNoRows):
				return ErrNotFound
			case err != nil:
				return err
			}
			return fmt.Errorf("%w: task is %s, expected %s", ErrConflict, cur, tr.From)
		}
		var data map[string]any
		if tr.ErrorCode != "" {
			data = map[string]any{"error_code": tr.ErrorCode, "error_message": tr.ErrorMessage}
		}
		if err := insertEvent(ctx, tx, id, now, "state_changed", string(tr.From), string(tr.To), tr.Actor, tr.Message, data); err != nil {
			return err
		}
		if d := tr.Decision; d != nil {
			if _, err := tx.ExecContext(ctx, `INSERT INTO approvals (task_id, attempt, decision, commit_sha, comment, actor, created_at)
				SELECT id, attempt, ?, commit_sha, ?, ?, ? FROM tasks WHERE id = ?`, d.Kind, d.Comment, tr.Actor, now, id); err != nil {
				return err
			}
		}
		out, err = scanTask(tx.QueryRowContext(ctx, `SELECT `+taskColumns+` FROM tasks WHERE id = ?`, id))
		return err
	})
	if err != nil {
		return nil, err
	}
	s.bus.Publish(&events.TaskChanged{Task: out, From: tr.From})
	return out, nil
}

// TaskWorkspace are fields set once the worker has prepared the task.
type TaskWorkspace struct {
	Branch         string
	WorktreePath   string
	AgentSessionID string
}

// SetTaskWorkspace records branch, worktree and agent session for the current attempt.
func (s *Store) SetTaskWorkspace(ctx context.Context, id string, ws TaskWorkspace) error {
	return s.updateTask(ctx, id, `branch = ?, worktree_path = ?, agent_session_id = ?`, ws.Branch, ws.WorktreePath, ws.AgentSessionID)
}

// SetTaskPlan stores the research phase's plan.
func (s *Store) SetTaskPlan(ctx context.Context, id, plan string) error {
	return s.updateTask(ctx, id, `plan = ?`, plan)
}

// SetTaskCommit records the delivered branch head.
func (s *Store) SetTaskCommit(ctx context.Context, id, sha string) error {
	return s.updateTask(ctx, id, `commit_sha = ?`, sha)
}

// SetTaskPR records the task's pull request.
func (s *Store) SetTaskPR(ctx context.Context, id, url string) error {
	return s.updateTask(ctx, id, `pr_url = ?`, url)
}

// SetWorktreeRemoved records that the worktree of the given attempt was
// deleted; it changes nothing if the task has moved on to another attempt.
func (s *Store) SetWorktreeRemoved(ctx context.Context, id string, attempt int) error {
	return s.updateTask(ctx, id, `worktree_removed_at = CASE WHEN attempt = ? THEN ? ELSE worktree_removed_at END`, attempt, s.ts())
}

// RequestCancel flags an active task for cancellation and records who asked.
// It returns ErrConflict if the task is no longer in an active state.
func (s *Store) RequestCancel(ctx context.Context, id, actor string) error {
	var out *task.Task
	err := s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE tasks SET cancel_requested = 1, version = version + 1, updated_at = ?
			WHERE id = ? AND state IN (?, ?, ?, ?)`, s.ts(), id,
			task.Researching, task.Implementing, task.Verifying, task.CreatingPR)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			if _, err := scanTask(tx.QueryRowContext(ctx, `SELECT `+taskColumns+` FROM tasks WHERE id = ?`, id)); err != nil {
				return err // ErrNotFound
			}
			return ErrConflict
		}
		if err := insertEvent(ctx, tx, id, s.ts(), "cancel_requested", "", "", actor, "", nil); err != nil {
			return err
		}
		out, err = scanTask(tx.QueryRowContext(ctx, `SELECT `+taskColumns+` FROM tasks WHERE id = ?`, id))
		return err
	})
	if err != nil {
		return err
	}
	s.bus.Publish(&events.TaskChanged{Task: out})
	return nil
}

func (s *Store) updateTask(ctx context.Context, id, set string, args ...any) error {
	var out *task.Task
	err := s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE tasks SET `+set+`, version = version + 1, updated_at = ? WHERE id = ?`, append(args, s.ts(), id)...) //nolint:gosec // G202: set is a constant from callers in this package
		if err != nil {
			return err
		}
		if err := expectOne(res); err != nil {
			return err
		}
		out, err = scanTask(tx.QueryRowContext(ctx, `SELECT `+taskColumns+` FROM tasks WHERE id = ?`, id))
		return err
	})
	if err != nil {
		return err
	}
	s.bus.Publish(&events.TaskChanged{Task: out})
	return nil
}

// TaskEvent is an audit log row.
type TaskEvent struct {
	ID      int64          `json:"id"`
	TaskID  string         `json:"task_id"`
	TS      string         `json:"ts"`
	Type    string         `json:"type"`
	From    string         `json:"from_state,omitempty"`
	To      string         `json:"to_state,omitempty"`
	Actor   string         `json:"actor"`
	Message string         `json:"message,omitempty"`
	Data    map[string]any `json:"data,omitempty"`
}

// AddTaskEvent appends an audit event outside a state transition.
func (s *Store) AddTaskEvent(ctx context.Context, taskID, typ, actor, message string, data map[string]any) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		return insertEvent(ctx, tx, taskID, s.ts(), typ, "", "", actor, message, data)
	})
}

// ListTaskEvents returns the audit log of a task, oldest first.
func (s *Store) ListTaskEvents(ctx context.Context, taskID string) ([]TaskEvent, error) {
	rows, err := s.r.QueryContext(ctx, `SELECT id, task_id, ts, type, from_state, to_state, actor, message, data FROM task_events WHERE task_id = ? ORDER BY id`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TaskEvent{}
	for rows.Next() {
		var e TaskEvent
		var data string
		if err := rows.Scan(&e.ID, &e.TaskID, &e.TS, &e.Type, &e.From, &e.To, &e.Actor, &e.Message, &data); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(data), &e.Data)
		out = append(out, e)
	}
	return out, rows.Err()
}

func insertEvent(ctx context.Context, tx *sql.Tx, taskID, ts, typ, from, to, actor, msg string, data map[string]any) error {
	b := []byte("{}")
	if data != nil {
		var err error
		if b, err = json.Marshal(data); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO task_events (task_id, ts, type, from_state, to_state, actor, message, data) VALUES (?,?,?,?,?,?,?,?)`,
		taskID, ts, typ, from, to, actor, msg, string(b))
	return err
}

// TaskIDBySourceRef returns the id of repo's task created from ref, or "".
func (s *Store) TaskIDBySourceRef(ctx context.Context, repoID, ref string) (string, error) {
	var id string
	err := s.r.QueryRowContext(ctx, `SELECT id FROM tasks WHERE repository_id = ? AND source_ref = ?`, repoID, ref).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}
