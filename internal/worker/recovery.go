package worker

import (
	"context"
	"fmt"

	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/procutil"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/store"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/task"
)

// Recover reconciles the database with reality after a restart. It must run
// before the scheduler starts.
//
// Phase 1 policy (no re-attach yet): any agent process still alive from the
// previous run is stopped — verified by PID + start time so an unrelated
// process that reused the PID is never touched — its execution is marked
// orphaned and the task FAILED(orchestrator_restart). Nothing is re-run
// automatically, so a task can never execute twice; the user retries from the UI.
func (m *Manager) Recover(ctx context.Context) error {
	execs, err := m.store.RunningExecutions(ctx)
	if err != nil {
		return err
	}
	for _, e := range execs {
		msg := "orchestrator restarted; process already gone"
		switch {
		case e.PID <= 0 || e.ProcStartedAt == "":
			// Crashed between starting the agent and recording it, or the record
			// failed: identity cannot be verified, so nothing is signalled.
			msg = "orchestrator restarted; process identity unknown, check for a leftover agent manually"
			m.log.Warn("orphaned execution without process identity", "task_id", e.TaskID, "execution_id", e.ID, "pid", e.PID)
		case procutil.KillGroup(e.PGID, e.PID, e.ProcStartedAt, m.grace):
			m.log.Warn("stopped orphaned agent", "task_id", e.TaskID, "pid", e.PID)
			msg = fmt.Sprintf("orchestrator restarted; stopped orphaned process group %d", e.PGID)
		}
		if err := m.store.FinishExecution(ctx, e.ID, store.ExecutionResult{Status: store.ExecOrphaned, ErrorMessage: msg}); err != nil {
			return err
		}
	}

	tasks, err := m.store.UnfinishedTasks(ctx)
	if err != nil {
		return err
	}
	for _, t := range tasks {
		if !t.State.Active() {
			continue // WAITING_APPROVAL survives restarts as is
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
