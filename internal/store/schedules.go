package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/events"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/task"
)

// ActorSchedule is the actor of tasks created by a schedule.
const ActorSchedule = "schedule"

// ActorGitHubIssue is the actor of tasks imported from GitHub issues.
const ActorGitHubIssue = "github_issue"

// Schedule creates a task from a template on a cron expression.
type Schedule struct {
	ID            string
	RepositoryID  string
	Title         string
	Instruction   string
	Cron          string
	Enabled       bool
	Research      bool
	TimeoutSec    int
	BudgetUSD     float64
	MaxIterations int
	NextRunAt     *time.Time // nil when disabled or never due
	LastRunAt     *time.Time
	LastTaskID    string
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

const scheduleColumns = `id, repository_id, title, instruction, cron, enabled, research, timeout_sec, budget_usd,
	max_iterations, next_run_at, last_run_at, last_task_id, created_at, updated_at`

func scanSchedule(row interface{ Scan(...any) error }) (*Schedule, error) {
	sc := &Schedule{}
	var next, last sql.NullString
	var created, updated string
	err := row.Scan(&sc.ID, &sc.RepositoryID, &sc.Title, &sc.Instruction, &sc.Cron, &sc.Enabled, &sc.Research,
		&sc.TimeoutSec, &sc.BudgetUSD, &sc.MaxIterations, &next, &last, &sc.LastTaskID, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	sc.NextRunAt, sc.LastRunAt = parseTimePtr(next), parseTimePtr(last)
	sc.CreatedAt, sc.UpdatedAt = parseTime(created), parseTime(updated)
	return sc, nil
}

func timeArg(t *time.Time) any {
	if t == nil {
		return nil
	}
	return fmtTime(*t)
}

// CreateSchedule stores sc and assigns its ID and times.
func (s *Store) CreateSchedule(ctx context.Context, sc *Schedule) error {
	sc.ID = NewID()
	now := s.now()
	sc.CreatedAt, sc.UpdatedAt = now, now
	_, err := s.w.ExecContext(ctx, `INSERT INTO schedules (`+scheduleColumns+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		sc.ID, sc.RepositoryID, sc.Title, sc.Instruction, sc.Cron, sc.Enabled, sc.Research, sc.TimeoutSec, sc.BudgetUSD,
		sc.MaxIterations, timeArg(sc.NextRunAt), timeArg(sc.LastRunAt), sc.LastTaskID, fmtTime(now), fmtTime(now))
	return mapConstraint(err)
}

// GetSchedule returns a schedule by id.
func (s *Store) GetSchedule(ctx context.Context, id string) (*Schedule, error) {
	return scanSchedule(s.r.QueryRowContext(ctx, `SELECT `+scheduleColumns+` FROM schedules WHERE id = ?`, id))
}

// ListSchedules returns all schedules, oldest first.
func (s *Store) ListSchedules(ctx context.Context) ([]*Schedule, error) {
	return s.querySchedules(ctx, `SELECT `+scheduleColumns+` FROM schedules ORDER BY id`)
}

// DueSchedules returns enabled schedules whose next run is at or before now.
func (s *Store) DueSchedules(ctx context.Context, now time.Time) ([]*Schedule, error) {
	return s.querySchedules(ctx, `SELECT `+scheduleColumns+` FROM schedules
		WHERE enabled = 1 AND next_run_at IS NOT NULL AND next_run_at <= ? ORDER BY next_run_at, id`, fmtTime(now))
}

func (s *Store) querySchedules(ctx context.Context, q string, args ...any) ([]*Schedule, error) {
	rows, err := s.r.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Schedule{}
	for rows.Next() {
		sc, err := scanSchedule(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sc)
	}
	return out, rows.Err()
}

// UpdateSchedule saves the editable fields of sc (template, cron, enabled,
// next run).
func (s *Store) UpdateSchedule(ctx context.Context, sc *Schedule) error {
	sc.UpdatedAt = s.now()
	res, err := s.w.ExecContext(ctx, `UPDATE schedules SET title=?, instruction=?, cron=?, enabled=?, research=?, timeout_sec=?,
		budget_usd=?, max_iterations=?, next_run_at=?, updated_at=? WHERE id=?`,
		sc.Title, sc.Instruction, sc.Cron, sc.Enabled, sc.Research, sc.TimeoutSec, sc.BudgetUSD, sc.MaxIterations,
		timeArg(sc.NextRunAt), fmtTime(sc.UpdatedAt), sc.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteSchedule removes a schedule. Tasks it created are kept.
func (s *Store) DeleteSchedule(ctx context.Context, id string) error {
	res, err := s.w.ExecContext(ctx, `DELETE FROM schedules WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// FireSchedule records that sc's run due at sc.NextRunAt happened and moves
// the next run to next (nil for none). When t is not nil it is created as
// the run's task in the same transaction. The update only applies if the
// schedule's next run is still the one that was due, so two callers cannot
// both fire it (ErrConflict); a crash leaves either both changes or neither.
func (s *Store) FireSchedule(ctx context.Context, sc *Schedule, next *time.Time, t *task.Task) error {
	if sc.NextRunAt == nil {
		return fmt.Errorf("%w: schedule has no due run", ErrConflict)
	}
	now := s.now()
	if t != nil {
		t.ID, t.State, t.Attempt, t.Source = NewID(), task.Pending, 1, "schedule"
		t.CreatedAt, t.UpdatedAt = now, now
	}
	err := s.tx(ctx, func(tx *sql.Tx) error {
		lastTask := sc.LastTaskID
		if t != nil {
			if err := insertTask(ctx, tx, t, ActorSchedule); err != nil {
				return err
			}
			lastTask = t.ID
		}
		res, err := tx.ExecContext(ctx, `UPDATE schedules SET next_run_at = ?, last_run_at = ?, last_task_id = ?, updated_at = ?
			WHERE id = ? AND enabled = 1 AND next_run_at = ?`,
			timeArg(next), fmtTime(now), lastTask, fmtTime(now), sc.ID, fmtTime(*sc.NextRunAt))
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("%w: schedule changed or already fired", ErrConflict)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if t != nil {
		s.bus.Publish(&events.TaskChanged{Task: t})
	}
	return nil
}
