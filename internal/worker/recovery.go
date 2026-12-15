package worker

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/gitwt"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/procutil"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/runtime"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/store"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/task"
)

// Recover reconciles the database with reality after a restart. It must run
// before the scheduler starts.
//
// An execution still marked running is adopted when its process can be
// identified (PID + start time) and it belongs to the task's current phase:
// a live agent is followed to its end, and an agent that finished while the
// orchestrator was down has its result read from its output file. Either way
// the pipeline then continues from that phase. Nothing is ever started again
// for work that was already running, so a task never executes twice.
//
// Executions that cannot be adopted are stopped (only after verifying their
// identity) and marked orphaned; their tasks become FAILED(orchestrator_restart)
// and the user retries from the UI.
func (m *Manager) Recover(ctx context.Context) error {
	execs, err := m.store.RunningExecutions(ctx)
	if err != nil {
		return err
	}
	adopted := map[string]bool{}
	// An orchestrator command (verify, git, gh) whose process cannot be
	// identified may still be running; starting the stage again in the same
	// worktree could run it twice.
	unknownCmd := map[string]bool{}
	for _, e := range execs {
		if e.Kind != "agent" && (e.PID <= 0 || e.ProcStartedAt == "") {
			unknownCmd[e.TaskID] = true
		}
	}
	for _, e := range execs {
		ok, err := m.recoverExecution(ctx, e)
		if err != nil {
			return err
		}
		if ok {
			adopted[e.TaskID] = true
		}
	}

	tasks, err := m.store.UnfinishedTasks(ctx)
	if err != nil {
		return err
	}
	for _, t := range tasks {
		if !t.State.Active() || adopted[t.ID] {
			continue // WAITING_APPROVAL survives restarts as is
		}
		if (t.State == task.Verifying || t.State == task.CreatingPR) && !t.CancelRequested && !unknownCmd[t.ID] {
			// Verify and delivery are the orchestrator's own idempotent stages:
			// their previous commands (if any) were identified and stopped above,
			// so run the stage again.
			err := m.resumeStage(ctx, t)
			if err == nil {
				m.log.Warn("re-running stage after restart", "task_id", t.ID, "state", t.State)
				continue
			}
			m.log.Warn("cannot resume stage", "task_id", t.ID, "state", t.State, "err", err)
		}
		to, code, msg := task.Failed, task.ErrOrchestratorRestart, "orchestrator restarted while the task was running; retry to run it again"
		if t.CancelRequested {
			to, code, msg = task.Cancelled, "", "cancelled (finalized after restart)"
		}
		_, err := m.store.TransitionTask(ctx, t.ID, store.Transition{From: t.State, To: to, Actor: store.ActorRecovery, ErrorCode: code, ErrorMessage: msg, Message: msg})
		if err != nil {
			return fmt.Errorf("recover task %s: %w", t.ID, err)
		}
		m.log.Warn("recovered unfinished task", "task_id", t.ID, "from", t.State, "to", to)
	}
	return nil
}

// recoverExecution adopts e or, when it cannot be adopted, stops its process
// and marks it orphaned. It reports whether e was adopted.
func (m *Manager) recoverExecution(ctx context.Context, e *store.Execution) (bool, error) {
	log := m.log.With("task_id", e.TaskID, "execution_id", e.ID, "pid", e.PID)
	orphan := func(reason string) (bool, error) {
		msg := "orchestrator restarted; " + reason
		if e.PID > 0 && e.ProcStartedAt != "" && procutil.KillGroup(e.PGID, e.PID, e.ProcStartedAt, m.grace) {
			log.Warn("stopped orphaned agent", "reason", reason)
			msg += fmt.Sprintf("; stopped orphaned process group %d", e.PGID)
		}
		return false, m.store.FinishExecution(ctx, e.ID, store.ExecutionResult{Status: store.ExecOrphaned, ErrorMessage: msg})
	}

	if e.PID <= 0 || e.ProcStartedAt == "" {
		// Crashed between starting the agent and recording it, or the record
		// failed: identity cannot be verified, so nothing is signalled.
		log.Warn("orphaned execution without process identity")
		return false, m.store.FinishExecution(ctx, e.ID, store.ExecutionResult{Status: store.ExecOrphaned,
			ErrorMessage: "orchestrator restarted; process identity unknown, check for a leftover agent manually"})
	}
	t, err := m.store.GetTask(ctx, e.TaskID)
	if err != nil {
		return false, err
	}
	switch {
	case !t.State.Active() || string(t.State) != e.Phase || t.Attempt != e.Attempt:
		return orphan(fmt.Sprintf("execution (%s, attempt %d) no longer matches the task (%s, attempt %d)", e.Phase, e.Attempt, t.State, t.Attempt))
	case e.Kind != "agent":
		return orphan("only agent executions can be adopted")
	case t.WorktreePath == "":
		return orphan("task has no worktree")
	}
	rt, ok := m.runtimes[t.Runtime]
	if !ok {
		return orphan("unknown runtime " + t.Runtime)
	}
	m.mu.Lock()
	_, busy := m.running[t.ID]
	m.mu.Unlock()
	if busy {
		return orphan("another execution of the task was already adopted")
	}

	alive := !procutil.Gone(e.PID, e.ProcStartedAt)
	if !alive {
		// The leader is gone; stop any children it left behind before reading the result.
		procutil.KillGroup(e.PGID, e.PID, e.ProcStartedAt, m.grace)
	}
	h, err := rt.Adopt(runtime.ProcessRecord{
		PID: e.PID, PGID: e.PGID, ProcStartedAt: e.ProcStartedAt, SessionID: e.AgentSessionID,
		StdoutPath: e.LogPath, StderrPath: stderrPath(e.LogPath),
		StdoutOffset: e.StdoutOffset, StderrOffset: e.StderrOffset,
	})
	if err != nil {
		return orphan("adopt failed: " + err.Error())
	}

	// The time limit keeps counting from the task's start, across the restart.
	timeout := time.Duration(t.TimeoutSec) * time.Second
	if t.StartedAt != nil {
		timeout -= time.Since(*t.StartedAt)
	}
	timeout = max(timeout, time.Millisecond)

	m.mu.Lock()
	entry := m.spawnLocked(t.ID, t.RepositoryID, timeout, func(ctx context.Context) { m.resumeAdopted(ctx, t, e, h, alive) })
	if t.CancelRequested {
		entry.cancel(errCancelled)
	}
	m.mu.Unlock()
	log.Warn("adopted agent from previous run", "phase", e.Phase, "alive", alive)
	return true, nil
}

// stderrPath derives an execution's stderr file from its stdout log path
// (see runPhase).
func stderrPath(stdout string) string {
	return store.StderrPath(stdout)
}

// resumeAdopted follows an adopted agent and then continues the pipeline.
// alive is whether the agent was still running when it was adopted.
func (m *Manager) resumeAdopted(ctx context.Context, t *task.Task, e *store.Execution, h runtime.Handle, alive bool) {
	log := m.log.With("task_id", t.ID, "attempt", t.Attempt, "adopted", true)
	dbctx := context.WithoutCancel(ctx)
	m.finish(dbctx, t.ID, m.continueAdopted(ctx, dbctx, t, e, h, alive, log), log)
}

func (m *Manager) continueAdopted(ctx, dbctx context.Context, t *task.Task, e *store.Execution, h runtime.Handle, alive bool, log *slog.Logger) store.Transition {
	res, stop := m.supervise(ctx, dbctx, t.ID, t.State, e.ID, h, log)
	if stop != nil {
		// An agent that was already gone without a result died with (or because
		// of) the orchestrator. One that was adopted alive and later ended
		// without a result failed on its own and keeps agent_error.
		if !alive && stop.To == task.Failed && stop.ErrorCode == task.ErrAgent && res.Reason == "" {
			stop.ErrorCode = task.ErrOrchestratorRestart
			stop.ErrorMessage = "orchestrator restarted and the agent ended without a result; retry to run it again"
		}
		return *stop
	}
	ws, err := m.workspaceOf(dbctx, t)
	if err != nil {
		return failFrom(t.State, task.ErrInternal, "resume after restart: "+err.Error())
	}
	return m.advance(ctx, dbctx, t, ws, res, log)
}

// resumeStage starts a worker that re-runs the stage (VERIFYING or
// CREATING_PR) a previous run left the task in.
func (m *Manager) resumeStage(ctx context.Context, t *task.Task) error {
	if t.State == task.CreatingPR && t.PRURL != "" {
		// The PR exists: delivery finished except possibly the worktree cleanup.
		_, err := m.store.TransitionTask(ctx, t.ID, store.Transition{From: task.CreatingPR, To: task.Completed,
			Actor: store.ActorRecovery, Message: "Draft PR: " + t.PRURL})
		return err
	}
	ws, err := m.workspaceOf(ctx, t)
	if err != nil {
		return err
	}
	timeout := time.Duration(t.TimeoutSec) * time.Second
	if t.StartedAt != nil {
		timeout -= time.Since(*t.StartedAt)
	}
	if t.State == task.CreatingPR {
		// Delivery may follow an approval given long after the task's own
		// timeout ran out; it runs no agent, so give it the approval budget.
		timeout = max(timeout, approvedDeliveryTimeout)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, busy := m.running[t.ID]; busy {
		return fmt.Errorf("task already has a worker")
	}
	m.spawnLocked(t.ID, t.RepositoryID, max(timeout, time.Millisecond), func(ctx context.Context) {
		log := m.log.With("task_id", t.ID, "attempt", t.Attempt, "resumed", true)
		dbctx := context.WithoutCancel(ctx)
		if t.State == task.CreatingPR {
			m.finish(dbctx, t.ID, m.deliver(ctx, dbctx, t, ws, "", log), log)
		} else {
			m.finish(dbctx, t.ID, m.verifyLoop(ctx, dbctx, t, ws, "", log), log)
		}
	})
	return nil
}

// workspaceOf rebuilds the workspace of an attempt that is already running.
func (m *Manager) workspaceOf(ctx context.Context, t *task.Task) (*workspace, error) {
	rt, ok := m.runtimes[t.Runtime]
	if !ok {
		return nil, fmt.Errorf("unknown runtime %s", t.Runtime)
	}
	repo, err := m.store.GetRepository(ctx, t.RepositoryID)
	if err != nil {
		return nil, fmt.Errorf("load repository: %w", err)
	}
	if fi, err := os.Stat(t.WorktreePath); err != nil || !fi.IsDir() {
		return nil, fmt.Errorf("worktree %s is missing", t.WorktreePath)
	}
	return &workspace{rt: rt, repo: repo, wt: &gitwt.Worktree{Path: t.WorktreePath, Branch: t.Branch, StartPoint: t.BaseBranch}}, nil
}
