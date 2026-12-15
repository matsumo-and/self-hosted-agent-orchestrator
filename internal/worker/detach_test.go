package worker

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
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
	gh := e.mgr.ghBin
	e.mgr = NewManager(Config{
		Store: e.st, Worktrees: e.wt, Runtimes: []runtime.Runtime{e.rt},
		LogsDir: e.logs, MaxWorkers: 1, StopGrace: 300 * time.Millisecond,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	e.mgr.ghBin = gh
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

// A detaching shutdown stops the orchestrator's own commands; the next start
// runs the stage again exactly once.
func TestShutdownDetachDuringVerifyReRunsVerify(t *testing.T) {
	e := setup(t, 1)
	e.mgr.detach = true
	e.setCommands(t, "", "sleep 1")
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=ok"})
	claim(t, e, tk)
	e.waitState(t, tk.ID, task.Verifying)
	waitFor(t, func() bool {
		execs, _ := e.st.ListExecutions(context.Background(), tk.ID)
		return len(execs) == 2 && execs[1].PID > 0
	})
	if err := e.mgr.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.st.GetTask(context.Background(), tk.ID); got.State != task.Verifying {
		t.Fatalf("task must stay in VERIFYING: %s", got.State)
	}

	e.restartManager(t)
	recoverNow(t, e)
	e.waitState(t, tk.ID, task.Completed)
	if s := execSummary(t, e, tk.ID); s != "agent:succeeded:0,verify:killed:0,verify:succeeded:0" {
		t.Fatalf("executions %s", s)
	}
}

func TestShutdownDetachDuringDeliveryOpensOnePR(t *testing.T) {
	e := setup(t, 1)
	e.mgr.detach = true
	origin := e.withRemote(t)
	mode := filepath.Join(origin, "fake-gh-mode")
	_ = os.WriteFile(mode, []byte("hang"), 0o600)
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=ok"})
	claim(t, e, tk)
	waitFor(t, func() bool { _, err := os.Stat(filepath.Join(origin, "fake-prs", "hang.pid")); return err == nil })
	if err := e.mgr.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.st.GetTask(context.Background(), tk.ID); got.State != task.CreatingPR || got.PRURL != "" {
		t.Fatalf("task must stay in CREATING_PR: %s %q", got.State, got.PRURL)
	}

	_ = os.Remove(mode)
	_ = os.Remove(filepath.Join(origin, "fake-prs", "hang.pid")) // the fake gh would count it as a PR
	e.restartManager(t)
	recoverNow(t, e)
	got := e.waitState(t, tk.ID, task.Completed)
	if got.PRURL != "https://github.com/o/r/pull/1" {
		t.Fatalf("pr %q", got.PRURL)
	}
	prs, _ := filepath.Glob(filepath.Join(origin, "fake-prs", "agent_*"))
	n := 0
	for _, p := range prs {
		if !strings.HasSuffix(p, ".body") {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d pull requests opened", n)
	}
}
