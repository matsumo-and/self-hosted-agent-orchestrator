// Package scheduler moves PENDING tasks to free workers.
package scheduler

import (
	"context"
	"log/slog"
	"time"

	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/store"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/task"
)

// Claimer starts tasks; implemented by *worker.Manager.
type Claimer interface {
	TryClaim(ctx context.Context, t *task.Task) (bool, error)
	Running() int
	MaxWorkers() int
}

// pageSize is how many pending tasks the scheduler reads at a time.
const pageSize = 100

// Scheduler polls the queue and is also woken explicitly when tasks are
// created or finish, so latency does not depend on the poll interval.
type Scheduler struct {
	store    *store.Store
	claimer  Claimer
	interval time.Duration
	wake     chan struct{}
	log      *slog.Logger
}

// New returns a Scheduler.
func New(s *store.Store, c Claimer, interval time.Duration, log *slog.Logger) *Scheduler {
	if log == nil {
		log = slog.Default()
	}
	return &Scheduler{store: s, claimer: c, interval: interval, wake: make(chan struct{}, 1), log: log}
}

// Wake triggers a scheduling pass soon. Never blocks.
func (s *Scheduler) Wake() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Run schedules until ctx is cancelled.
func (s *Scheduler) Run(ctx context.Context) {
	t := time.NewTicker(s.interval)
	defer t.Stop()
	for {
		s.pass(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-s.wake:
		}
	}
}

func (s *Scheduler) pass(ctx context.Context) {
	free := s.claimer.MaxWorkers() - s.claimer.Running()
	// Walk the queue in pages. Tasks of a repository at its own limit are
	// skipped (they stay PENDING and keep their place), so tasks behind them,
	// however many, may still start. Claimed tasks leave the queue, so the
	// offset is the number of tasks skipped so far.
	skipped := 0
	for free > 0 && ctx.Err() == nil {
		pending, err := s.store.PendingTasksPage(ctx, pageSize, skipped)
		if err != nil {
			if ctx.Err() == nil {
				s.log.Error("list pending tasks", "err", err)
			}
			return
		}
		for _, t := range pending {
			ok, err := s.claimer.TryClaim(ctx, t)
			if err != nil {
				s.log.Error("claim task", "task_id", t.ID, "err", err)
			}
			if ok {
				free--
			} else {
				skipped++
			}
			if free <= 0 || s.claimer.Running() >= s.claimer.MaxWorkers() {
				return
			}
		}
		if len(pending) < pageSize {
			return
		}
	}
}
