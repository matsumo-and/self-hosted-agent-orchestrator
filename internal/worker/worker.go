// Package worker runs tasks. Each claimed task gets one goroutine that is
// independent of any HTTP request: closing the browser never stops a task.
package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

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
		running: map[string]*runEntry{}, baseCtx: ctx, stopBase: stop, onFree: c.OnSlotFree, grace: c.StopGrace,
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
func (m *Manager) MaxWorkers() int { return m.max }

// TryClaim claims t (PENDING -> IMPLEMENTING) and starts a worker if a slot is
// free. It returns false when no slot is available or the task was taken.
func (m *Manager) TryClaim(ctx context.Context, t *task.Task) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || len(m.running) >= m.max {
		return false, nil
	}
	claimed, err := m.store.TransitionTask(ctx, t.ID, store.Transition{From: task.Pending, To: task.Implementing, Actor: store.ActorSystem, Message: "claimed by worker"})
	if errors.Is(err, store.ErrConflict) {
		return false, nil // cancelled or claimed concurrently
	}
	if err != nil {
		return false, err
	}
	timeout := time.Duration(claimed.TimeoutSec) * time.Second
	wctx, cancel := context.WithCancelCause(m.baseCtx)
	wctx, cancelTimeout := context.WithTimeoutCause(wctx, timeout, errTimeout)
	entry := &runEntry{cancel: cancel}
	m.running[t.ID] = entry
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer cancelTimeout()
		defer func() {
			m.mu.Lock()
			// A retry of the same task may already have registered a new worker.
			if m.running[t.ID] == entry {
				delete(m.running, t.ID)
			}
			m.mu.Unlock()
			cancel(nil)
			if m.onFree != nil {
				m.onFree()
			}
		}()
		m.execute(wctx, claimed)
	}()
	return true, nil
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
	for _, e := range m.running {
		e.cancel(errShutdown)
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
}

// minBudgetUSD is the smallest remaining budget worth starting an agent with.
const minBudgetUSD = 0.01

// execute runs one attempt of a task already in IMPLEMENTING.
func (m *Manager) execute(ctx context.Context, t *task.Task) {
	log := m.log.With("task_id", t.ID, "attempt", t.Attempt)
	log.Info("task started")
	// DB writes after cancellation must still succeed, so use a detached context.
	dbctx := context.WithoutCancel(ctx)

	outcome := m.runAgent(ctx, dbctx, t, log)
	// Agent output can echo secrets; redact everything that is stored or served.
	outcome.Message = Redact(outcome.Message)
	outcome.ErrorMessage = Redact(outcome.ErrorMessage)
	if _, err := m.store.TransitionTask(dbctx, t.ID, outcome); err != nil {
		log.Error("record task outcome", "err", err, "to", outcome.To)
		return
	}
	log.Info("task finished", "state", outcome.To, "error_code", outcome.ErrorCode)
}

func (m *Manager) runAgent(ctx, dbctx context.Context, t *task.Task, log *slog.Logger) store.Transition {
	fail := func(code task.ErrorCode, msg string) store.Transition {
		return store.Transition{From: task.Implementing, To: task.Failed, Actor: store.ActorSystem, ErrorCode: code, ErrorMessage: msg}
	}
	rt, ok := m.runtimes[t.Runtime]
	if !ok {
		return fail(task.ErrInternal, "unknown runtime "+t.Runtime)
	}
	repo, err := m.store.GetRepository(dbctx, t.RepositoryID)
	if err != nil {
		return fail(task.ErrInternal, "load repository: "+err.Error())
	}

	// Check the budget before creating a worktree so an exhausted task leaves nothing behind.
	remaining := t.BudgetUSD - t.CostUSD
	if remaining < minBudgetUSD {
		return fail(task.ErrBudgetExceeded, fmt.Sprintf("budget exhausted ($%.2f spent of $%.2f)", t.CostUSD, t.BudgetUSD))
	}

	branch := fmt.Sprintf("agent/%s-%d", strings.ToLower(t.ID), t.Attempt)
	if slug := gitwt.Slug(t.Title, 24); slug != "" {
		branch += "-" + slug
	}
	wt, err := m.wt.Create(ctx, repo.LocalPath, fmt.Sprintf("%s-%d", t.ID, t.Attempt), branch, t.BaseBranch)
	if err != nil {
		if c := m.stopOutcome(ctx); c != nil {
			return *c
		}
		return fail(task.ErrGit, err.Error())
	}
	sessionID := uuid.NewString()
	if err := m.store.SetTaskWorkspace(dbctx, t.ID, store.TaskWorkspace{Branch: wt.Branch, WorktreePath: wt.Path, AgentSessionID: sessionID}); err != nil {
		return fail(task.ErrInternal, err.Error())
	}

	execID := store.NewID()
	logDir := filepath.Join(m.logsDir, t.ID)
	if err := os.MkdirAll(logDir, 0o750); err != nil {
		return fail(task.ErrInternal, err.Error())
	}
	spec := runtime.RunSpec{
		WorkDir:      wt.Path,
		Prompt:       BuildPrompt(t, repo, wt),
		SessionID:    sessionID,
		Mode:         runtime.ModeEdit,
		MaxBudgetUSD: remaining,
		StdoutPath:   filepath.Join(logDir, execID+".ndjson"),
		StderrPath:   filepath.Join(logDir, execID+".stderr.log"),
	}
	exec := &store.Execution{ID: execID, TaskID: t.ID, Attempt: t.Attempt, Iteration: t.Iteration, Phase: string(task.Implementing),
		Kind: "agent", Command: rt.CommandLine(spec), LogPath: spec.StdoutPath, AgentSessionID: sessionID}
	if err := m.store.CreateExecution(dbctx, exec); err != nil {
		return fail(task.ErrInternal, err.Error())
	}

	if c := m.stopOutcome(ctx); c != nil { // cancelled while preparing
		_ = m.store.FinishExecution(dbctx, execID, store.ExecutionResult{Status: store.ExecKilled, ErrorMessage: "not started"})
		return *c
	}
	h, err := rt.Start(ctx, spec)
	if err != nil {
		_ = m.store.FinishExecution(dbctx, execID, store.ExecutionResult{Status: store.ExecFailed, ErrorMessage: err.Error()})
		return fail(task.ErrAgent, err.Error())
	}
	if err := m.store.SetExecutionProcess(dbctx, execID, h.PID(), h.PGID(), h.ProcStartedAt()); err != nil {
		log.Error("record process", "err", err)
	}
	log.Info("agent started", "pid", h.PID(), "execution_id", execID)

	// Stop the agent when the worker context ends (cancel / timeout / shutdown).
	stopped := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			h.Stop(m.grace) // no-op if the process already exited
		case <-stopped:
		}
	}()
	m.pumpLogs(dbctx, t.ID, execID, h.Events(), log)
	res, waitErr := h.Wait()
	close(stopped)

	er := store.ExecutionResult{ExitCode: &res.ExitCode, AgentSessionID: res.SessionID, ErrorMessage: Redact(res.ErrorMessage)}
	if res.CostUSD > 0 {
		er.CostUSD = &res.CostUSD
		if err := m.store.AddTaskCost(dbctx, t.ID, res.CostUSD); err != nil {
			log.Error("add cost", "err", err)
		}
	}
	if waitErr != nil && er.ErrorMessage == "" {
		er.ErrorMessage = Redact(waitErr.Error())
	}

	// A successful result wins even if a cancel/timeout arrived after the agent
	// had already finished its work.
	if c := m.stopOutcome(ctx); c != nil && !res.Success {
		er.Status = store.ExecKilled
		_ = m.store.FinishExecution(dbctx, execID, er)
		return *c
	}
	switch {
	case res.Success:
		er.Status = store.ExecSucceeded
		_ = m.store.FinishExecution(dbctx, execID, er)
		return store.Transition{From: task.Implementing, To: task.Completed, Actor: store.ActorSystem, Message: truncate(res.Summary, 2000)}
	case res.BudgetHit:
		er.Status = store.ExecFailed
		_ = m.store.FinishExecution(dbctx, execID, er)
		return fail(task.ErrBudgetExceeded, res.ErrorMessage)
	default:
		er.Status = store.ExecFailed
		_ = m.store.FinishExecution(dbctx, execID, er)
		return fail(task.ErrAgent, er.ErrorMessage)
	}
}

// stopOutcome maps a finished worker context to the task's final transition.
func (m *Manager) stopOutcome(ctx context.Context) *store.Transition {
	if ctx.Err() == nil {
		return nil
	}
	tr := store.Transition{From: task.Implementing, Actor: store.ActorSystem}
	switch cause := context.Cause(ctx); {
	case errors.Is(cause, errCancelled):
		tr.To, tr.Message = task.Cancelled, "cancelled by user"
	case errors.Is(cause, errTimeout):
		tr.To, tr.ErrorCode, tr.ErrorMessage = task.Failed, task.ErrTimeout, "task exceeded its time limit"
	case errors.Is(cause, errShutdown):
		tr.To, tr.ErrorCode, tr.ErrorMessage = task.Failed, task.ErrOrchestratorRestart, "orchestrator shut down while the task was running"
	default:
		tr.To, tr.ErrorCode, tr.ErrorMessage = task.Failed, task.ErrInternal, cause.Error()
	}
	return &tr
}

// pumpLogs persists agent events in small batches until the stream closes.
func (m *Manager) pumpLogs(ctx context.Context, taskID, execID string, evs <-chan runtime.Event, log *slog.Logger) {
	const maxBatch = 50
	batch := make([]store.NewLogEntry, 0, maxBatch)
	flush := func() {
		if err := m.store.AppendLogs(ctx, taskID, execID, batch); err != nil {
			log.Error("append logs", "err", err)
		}
		batch = batch[:0]
	}
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case e, ok := <-evs:
			if !ok {
				flush()
				return
			}
			batch = append(batch, store.NewLogEntry{TS: e.TS, Stream: e.Stream, Kind: e.Kind, Content: Redact(e.Content)})
			if len(batch) >= maxBatch {
				flush()
			}
		case <-tick.C:
			if len(batch) > 0 {
				flush()
			}
		}
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "…"
}
