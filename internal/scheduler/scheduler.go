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

// scanAhead is how many pending tasks beyond the free slots one pass looks at.
const scanAhead = 100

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
	if free <= 0 {
		return
	}
	// Look past the free slot count: tasks of a repository at its own limit
	// are skipped, and the ones behind them may still start.
	pending, err := s.store.PendingTasks(ctx, free+scanAhead)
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
			continue
		}
		if ok {
			free--
		}
		if free <= 0 || s.claimer.Running() >= s.claimer.MaxWorkers() {
			return
		}
	}
}
