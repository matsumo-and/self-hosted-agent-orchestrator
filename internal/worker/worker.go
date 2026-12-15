// Package worker runs tasks. Each claimed task gets one goroutine that is
// independent of any HTTP request: closing the browser never stops a task.
package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/gitwt"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/runtime"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/store"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/task"
)

// DefaultStopGrace is how long an agent gets to exit after SIGTERM.
const DefaultStopGrace = 10 * time.Second

// Cancellation causes.
var (
	errCancelled = errors.New("cancelled by user")
	errTimeout   = errors.New("task timed out")
	errShutdown  = errors.New("orchestrator shutting down")
	// errDetach stops supervising without touching the agent: it keeps running
	// and the next start adopts it (see Recover).
	errDetach = errors.New("orchestrator detaching for restart")
)

// Manager owns all running workers.
type Manager struct {
	store    *store.Store
	wt       *gitwt.Manager
	runtimes map[string]runtime.Runtime
	logsDir  string
	max      int
	log      *slog.Logger
	onFree   func()
	grace    time.Duration
	ghBin    string
	detach   bool

	mu       sync.Mutex
	running  map[string]*runEntry
	wg       sync.WaitGroup
	closed   bool
	baseCtx  context.Context
	stopBase context.CancelFunc
}

// Config configures a Manager.
type Config struct {
	Store      *store.Store
	Worktrees  *gitwt.Manager
	Runtimes   []runtime.Runtime
	LogsDir    string
	MaxWorkers int
	Logger     *slog.Logger
	// OnSlotFree is called after a worker exits (e.g. to wake the scheduler).
	OnSlotFree func()
	// StopGrace defaults to DefaultStopGrace.
	StopGrace time.Duration
	// GHBin is the gh CLI used to open pull requests ("gh" when empty).
	GHBin string
	// DetachOnShutdown leaves running agents alive on Shutdown so the next
	// start adopts them; otherwise they are stopped and their tasks fail.
	DetachOnShutdown bool
}

// NewManager returns a Manager.
func NewManager(c Config) *Manager {
	rts := map[string]runtime.Runtime{}
	for _, r := range c.Runtimes {
		rts[r.Name()] = r
	}
	if c.Logger == nil {
		c.Logger = slog.Default()
	}
	if c.StopGrace <= 0 {
		c.StopGrace = DefaultStopGrace
	}
	ctx, stop := context.WithCancel(context.Background())
	return &Manager{
		store: c.Store, wt: c.Worktrees, runtimes: rts, logsDir: c.LogsDir, max: c.MaxWorkers, log: c.Logger,
		running: map[string]*runEntry{}, baseCtx: ctx, stopBase: stop, onFree: c.OnSlotFree, grace: c.StopGrace, ghBin: c.GHBin, detach: c.DetachOnShutdown,
	}
}

// HasRuntime reports whether name is a registered runtime.
func (m *Manager) HasRuntime(name string) bool {
	_, ok := m.runtimes[name]
	return ok
}

// RuntimeNames lists registered runtimes.
func (m *Manager) RuntimeNames() []string {
	var out []string
	for n := range m.runtimes {
		out = append(out, n)
	}
	return out
}

// Running returns the number of active workers.
func (m *Manager) Running() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.running)
}

// MaxWorkers returns the concurrency limit.
func (m *Manager) MaxWorkers() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.max
}

// SetMaxWorkers changes the concurrency limit. Lowering it does not stop
// running tasks; no new task starts until enough of them finish.
func (m *Manager) SetMaxWorkers(n int) {
	m.mu.Lock()
	grew := n > m.max
	m.max = n
	m.mu.Unlock()
	if grew && m.onFree != nil {
		m.onFree() // let the scheduler fill the new slots
	}
}

// runningInRepoLocked counts the workers of repoID. m.mu must be held.
func (m *Manager) runningInRepoLocked(repoID string) int {
	n := 0
	for _, e := range m.running {
		if e.repoID == repoID {
			n++
		}
	}
	return n
}

// TryClaim claims t (PENDING -> RESEARCHING, or IMPLEMENTING when research is
// off) and starts a worker if a slot is
// free. It returns false when no slot is available or the task was taken.
func (m *Manager) TryClaim(ctx context.Context, t *task.Task) (bool, error) {
	// Read the repository's limit before taking the lock (a slightly stale
	// limit is fine; the count of running workers is checked under the lock).
	repo, err := m.store.GetRepository(ctx, t.RepositoryID)
	if err != nil {
		return false, fmt.Errorf("repository of task %s: %w", t.ID, err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || len(m.running) >= m.max {
		return false, nil
	}
	if repo.MaxConcurrent > 0 && m.runningInRepoLocked(repo.ID) >= repo.MaxConcurrent {
		return false, nil // the repository is at its limit; other repositories may proceed
	}
	first := task.Implementing
	if t.Research {
		first = task.Researching
	}
	claimed, err := m.store.TransitionTask(ctx, t.ID, store.Transition{From: task.Pending, To: first, Actor: store.ActorSystem, Message: "claimed by worker"})
	if errors.Is(err, store.ErrConflict) {
		return false, nil // cancelled or claimed concurrently
	}
	if err != nil {
		return false, err
	}
	m.spawnLocked(claimed.ID, claimed.RepositoryID, time.Duration(claimed.TimeoutSec)*time.Second, func(ctx context.Context) { m.execute(ctx, claimed) })
	return true, nil
}

// spawnLocked registers a worker for taskID and runs fn in its own goroutine
// with a context that ends on cancel, shutdown or after timeout. m.mu must be held.
func (m *Manager) spawnLocked(taskID, repoID string, timeout time.Duration, fn func(ctx context.Context)) *runEntry {
	wctx, cancel := context.WithCancelCause(m.baseCtx)
	wctx, cancelTimeout := context.WithTimeoutCause(wctx, timeout, errTimeout)
	entry := &runEntry{cancel: cancel, repoID: repoID}
	m.running[taskID] = entry
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer cancelTimeout()
		defer func() {
			m.mu.Lock()
			// A retry of the same task may already have registered a new worker.
			if m.running[taskID] == entry {
				delete(m.running, taskID)
			}
			m.mu.Unlock()
			cancel(nil)
			if m.onFree != nil {
				m.onFree()
			}
		}()
		fn(wctx)
	}()
	return entry
}

// Cancel cancels a task. PENDING tasks are cancelled directly; active tasks are
// flagged and their worker is stopped (the worker records CANCELLED).
func (m *Manager) Cancel(ctx context.Context, id, actor string) (*task.Task, error) {
	m.mu.Lock()
	defer m.mu.Unlock() // serializes with TryClaim so a claim cannot slip in between
	t, err := m.store.GetTask(ctx, id)
	if err != nil {
		return nil, err
	}
	switch {
	case t.State == task.Pending || t.State == task.WaitingApproval:
		return m.store.TransitionTask(ctx, id, store.Transition{From: t.State, To: task.Cancelled, Actor: actor, Message: "cancelled"})
	case t.State.Active():
		if err := m.store.RequestCancel(ctx, id, actor); err != nil {
			if errors.Is(err, store.ErrConflict) { // finished in the meantime
				if cur, gerr := m.store.GetTask(ctx, id); gerr == nil {
					return nil, &task.ErrInvalidTransition{From: cur.State, To: task.Cancelled}
				}
			}
			return nil, err
		}
		if e, ok := m.running[id]; ok {
			e.cancel(errCancelled)
			return m.store.GetTask(ctx, id)
		}
		// Active in the DB but no worker: only possible after a crash before
		// recovery ran. Resolve it directly.
		return m.store.TransitionTask(ctx, id, store.Transition{From: t.State, To: task.Cancelled, Actor: actor, Message: "cancelled (no live worker)"})
	default:
		return nil, &task.ErrInvalidTransition{From: t.State, To: task.Cancelled}
	}
}

// Shutdown stops accepting work, stops running agents and waits for workers to
// record their final state (FAILED: orchestrator_restart) or ctx to expire.
func (m *Manager) Shutdown(ctx context.Context) error {
	m.mu.Lock()
	m.closed = true
	cause := errShutdown
	if m.detach {
		cause = errDetach
	}
	for _, e := range m.running {
		e.cancel(cause)
	}
	m.mu.Unlock()
	done := make(chan struct{})
	go func() { m.wg.Wait(); close(done) }()
	select {
	case <-done:
		m.stopBase()
		return nil
	case <-ctx.Done():
		m.stopBase()
		return ctx.Err()
	}
}

// runEntry identifies one worker; comparing pointers keeps a finishing worker
// from unregistering a newer worker for the same task.
type runEntry struct {
	cancel context.CancelCauseFunc
	repoID string
}

// minBudgetUSD is the smallest remaining budget worth starting an agent with.
const minBudgetUSD = 0.01
