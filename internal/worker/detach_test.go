package worker

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/procutil"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/runtime"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/store"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/task"
)

// restartManager replaces e.mgr with a fresh manager on the same store, as a
// new orchestrator process would.
func (e *env) restartManager(t *testing.T) {
	t.Helper()
	e.mgr = NewManager(Config{
		Store: e.st, Worktrees: e.wt, Runtimes: []runtime.Runtime{e.rt},
		LogsDir: e.logs, MaxWorkers: 1, StopGrace: 300 * time.Millisecond,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	t.Cleanup(func() { _ = e.mgr.Shutdown(context.Background()) })
}

func TestShutdownDetachLeavesAgentForAdoption(t *testing.T) {
	e := setup(t, 1)
	e.mgr.detach = true
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=slow"})
	claim(t, e, tk)
	var agent *store.Execution
	waitFor(t, func() bool {
		execs := agentExecs(t, e, tk.ID)
		if len(execs) == 1 && execs[0].PID > 0 {
			agent = execs[0]
			return true
		}
		return false
	})

	start := time.Now()
	if err := e.mgr.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("detaching must not wait for the agent (%v)", time.Since(start))
	}
	if !procutil.Alive(agent.PID, agent.ProcStartedAt) {
		t.Fatal("agent was stopped by a detaching shutdown")
	}
	got, _ := e.st.GetTask(context.Background(), tk.ID)
	if got.State != task.Implementing {
		t.Fatalf("task must stay as it was: %s", got.State)
	}
	if execs := agentExecs(t, e, tk.ID); execs[0].Status != store.ExecRunning {
		t.Fatalf("execution must stay running: %s", execs[0].Status)
	}

	e.restartManager(t)
	recoverNow(t, e)
	e.waitState(t, tk.ID, task.Completed)
	if execs := agentExecs(t, e, tk.ID); len(execs) != 1 || execs[0].Status != store.ExecSucceeded {
		t.Fatalf("the same agent must be adopted, not re-run: %+v", execs)
	}
	logs, _ := e.st.ListLogs(context.Background(), tk.ID, 0, 1000)
	results := 0
	for _, l := range logs {
		if l.Kind == "result" {
			results++
		}
	}
	if results != 1 {
		t.Fatalf("result logged %d times", results)
	}
}

func TestShutdownStopFailsTask(t *testing.T) {
	e := setup(t, 1)
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=hang"})
	claim(t, e, tk)
	e.waitState(t, tk.ID, task.Implementing)
	waitFor(t, func() bool { x := agentExecs(t, e, tk.ID); return len(x) == 1 && x[0].PID > 0 })
	if err := e.mgr.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := e.waitState(t, tk.ID, task.Failed)
	if got.ErrorCode != task.ErrOrchestratorRestart {
		t.Fatalf("task %+v", got)
	}
}
