// Package schedule creates tasks from cron schedules.
package schedule

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/cron"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/store"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/task"
)

// NextRun returns the next run of expr strictly after now in the local time
// zone, or nil if there is none.
func NextRun(expr string, now time.Time) (*time.Time, error) {
	s, err := cron.Parse(expr)
	if err != nil {
		return nil, err
	}
	next := s.Next(now.In(time.Local))
	if next.IsZero() {
		return nil, nil
	}
	return &next, nil
}

// MinInterval is the shortest time allowed between two runs of a schedule.
const MinInterval = 10 * time.Minute

// MinGap returns the shortest time between runs of expr over its next 100
// runs after now (0 if it cannot be computed).
func MinGap(expr string, now time.Time) time.Duration {
	s, err := cron.Parse(expr)
	if err != nil {
		return 0
	}
	return s.MinInterval(now.In(time.Local), 100)
}

// Runner fires due schedules.
type Runner struct {
	Store   *store.Store
	Runtime string // runtime of created tasks
	Wake    func() // called after tasks were created
	Log     *slog.Logger
	Now     func() time.Time // for tests; defaults to time.Now
}

func (r *Runner) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// Run checks for due schedules every interval until ctx ends.
func (r *Runner) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if _, err := r.Tick(ctx); err != nil && ctx.Err() == nil {
			r.Log.Error("schedules", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Tick fires every due schedule once and returns the number of tasks created.
// Runs missed while the orchestrator was down are not made up: a due
// schedule fires once and its next run is computed from now. A run is skipped
// while the task of the schedule's previous run has not finished.
func (r *Runner) Tick(ctx context.Context) (int, error) {
	now := r.now()
	due, err := r.Store.DueSchedules(ctx, now)
	if err != nil {
		return 0, err
	}
	created := 0
	for _, sc := range due {
		ok, err := r.fire(ctx, sc, now)
		if err != nil && !errors.Is(err, store.ErrConflict) {
			r.Log.Error("fire schedule", "schedule_id", sc.ID, "err", err)
		}
		if ok {
			created++
		}
	}
	if created > 0 && r.Wake != nil {
		r.Wake()
	}
	return created, nil
}

func (r *Runner) fire(ctx context.Context, sc *store.Schedule, now time.Time) (bool, error) {
	log := r.Log.With("schedule_id", sc.ID)
	next, err := NextRun(sc.Cron, now)
	if err != nil { // stored expressions are validated; stop rather than fire on every tick
		log.Error("invalid cron expression; schedule stopped", "cron", sc.Cron, "err", err)
		return false, r.Store.FireSchedule(ctx, sc, nil, nil)
	}
	if sc.LastTaskID != "" {
		prev, err := r.Store.GetTask(ctx, sc.LastTaskID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return false, err // cannot tell whether it finished: try again next tick
		}
		if err == nil && !prev.State.Terminal() {
			log.Info("skipping scheduled run: the previous run's task has not finished", "task_id", prev.ID, "state", prev.State)
			return false, r.Store.FireSchedule(ctx, sc, next, nil)
		}
	}
	repo, err := r.Store.GetRepository(ctx, sc.RepositoryID)
	if err != nil {
		return false, err
	}
	t := &task.Task{Title: sc.Title, Instruction: sc.Instruction, RepositoryID: sc.RepositoryID, Runtime: r.Runtime,
		BaseBranch: repo.DefaultBranch, MaxIterations: sc.MaxIterations, TimeoutSec: sc.TimeoutSec, BudgetUSD: sc.BudgetUSD,
		Research: sc.Research}
	if err := r.Store.FireSchedule(ctx, sc, next, t); err != nil {
		return false, err
	}
	log.Info("scheduled task created", "task_id", t.ID)
	return true, nil
}
