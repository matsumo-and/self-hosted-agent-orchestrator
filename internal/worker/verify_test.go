package worker

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/procutil"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/store"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/task"
)

const verifyFixed = `test -f fixed.txt || { echo "fixed.txt missing"; exit 1; }`

func (e *env) setCommands(t *testing.T, setup, verify string) {
	t.Helper()
	e.repo.SetupCommand, e.repo.VerifyCommand = setup, verify
	if err := e.st.UpdateRepository(context.Background(), e.repo); err != nil {
		t.Fatal(err)
	}
}

// execSummary renders executions as kind:status[:iteration] for assertions.
func execSummary(t *testing.T, e *env, id string) string {
	t.Helper()
	execs, err := e.st.ListExecutions(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var parts []string
	for _, x := range execs {
		parts = append(parts, x.Kind+":"+x.Status+":"+string(rune('0'+x.Iteration)))
	}
	return strings.Join(parts, ",")
}

func TestVerifyPasses(t *testing.T) {
	e := setup(t, 1)
	e.setCommands(t, "", "test -f a.txt && echo verify-ok")
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=ok"})
	claim(t, e, tk)
	got := e.waitState(t, tk.ID, task.Completed)
	if evs := strings.Join(stateEvents(t, e, tk.ID), ","); evs != "PENDING,IMPLEMENTING,VERIFYING,COMPLETED" {
		t.Fatalf("transitions %s", evs)
	}
	if s := execSummary(t, e, tk.ID); s != "agent:succeeded:0,verify:succeeded:0" {
		t.Fatalf("executions %s", s)
	}
	logs, _ := e.st.ListLogs(context.Background(), tk.ID, 0, 1000)
	found := false
	for _, l := range logs {
		found = found || (l.Kind == "verify" && l.Content == "verify-ok")
	}
	if !found || got.Iteration != 0 {
		t.Fatalf("verify output not logged (iteration %d)", got.Iteration)
	}
}

func TestFeedbackLoopFixesFailure(t *testing.T) {
	e := setup(t, 1)
	e.setCommands(t, "", verifyFixed)
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=ok FAKE_FIX=2"}) // fixed by the 2nd run (round 1 of 1)
	claim(t, e, tk)
	got := e.waitState(t, tk.ID, task.Completed)
	if got.Iteration != 1 {
		t.Fatalf("iteration %d", got.Iteration)
	}
	if s := execSummary(t, e, tk.ID); s != "agent:succeeded:0,verify:failed:0,agent:succeeded:1,verify:succeeded:1" {
		t.Fatalf("executions %s", s)
	}
	execs, _ := e.st.ListExecutions(context.Background(), tk.ID)
	if !strings.Contains(execs[2].Command, "--resume "+got.AgentSessionID) {
		t.Fatalf("feedback round must resume the session: %s", execs[2].Command)
	}
	if evs := strings.Join(stateEvents(t, e, tk.ID), ","); evs != "PENDING,IMPLEMENTING,VERIFYING,IMPLEMENTING,VERIFYING,COMPLETED" {
		t.Fatalf("transitions %s", evs)
	}
}

func TestFeedbackLoopGivesUp(t *testing.T) {
	e := setup(t, 1)
	token := "ghp_" + strings.Repeat("a", 36)
	e.setCommands(t, "", "echo leaked "+token+"; "+verifyFixed)
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=ok"}) // never fixes
	claim(t, e, tk)
	got := e.waitState(t, tk.ID, task.Failed)
	// createTask uses MaxIterations 1: one feedback round, then give up.
	if got.ErrorCode != task.ErrMaxIterations || got.Iteration != 1 || !strings.Contains(got.ErrorMessage, "fixed.txt missing") {
		t.Fatalf("task %+v", got)
	}
	if strings.Contains(got.ErrorMessage, token) {
		t.Fatal("secret in verify output was not redacted")
	}
	logs, _ := e.st.ListLogs(context.Background(), tk.ID, 0, 1000)
	for _, l := range logs {
		if strings.Contains(l.Content, token) {
			t.Fatal("secret stored in logs")
		}
	}
	if s := execSummary(t, e, tk.ID); s != "agent:succeeded:0,verify:failed:0,agent:succeeded:1,verify:failed:1" {
		t.Fatalf("executions %s", s)
	}
}

func TestSetupRunsBeforeAgent(t *testing.T) {
	e := setup(t, 1)
	e.setCommands(t, "echo ready > setup.txt", "test -f setup.txt")
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=ok"})
	claim(t, e, tk)
	e.waitState(t, tk.ID, task.Completed)
	if s := execSummary(t, e, tk.ID); s != "setup:succeeded:0,agent:succeeded:0,verify:succeeded:0" {
		t.Fatalf("executions %s", s)
	}
}

func TestSetupFailureStopsTask(t *testing.T) {
	e := setup(t, 1)
	e.setCommands(t, "echo cannot install; exit 3", "true")
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=ok"})
	claim(t, e, tk)
	got := e.waitState(t, tk.ID, task.Failed)
	if got.ErrorCode != task.ErrSetup || !strings.Contains(got.ErrorMessage, "cannot install") {
		t.Fatalf("task %+v", got)
	}
	if s := execSummary(t, e, tk.ID); s != "setup:failed:0" {
		t.Fatalf("the agent must not run after a failed setup: %s", s)
	}
}

func TestCancelDuringVerify(t *testing.T) {
	e := setup(t, 1)
	e.setCommands(t, "", "sleep 30")
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=ok"})
	claim(t, e, tk)
	e.waitState(t, tk.ID, task.Verifying)
	var verify *store.Execution
	waitFor(t, func() bool {
		execs, _ := e.st.ListExecutions(context.Background(), tk.ID)
		if len(execs) == 2 && execs[1].PID > 0 {
			verify = execs[1]
			return true
		}
		return false
	})
	if _, err := e.mgr.Cancel(context.Background(), tk.ID, store.ActorUser); err != nil {
		t.Fatal(err)
	}
	e.waitState(t, tk.ID, task.Cancelled)
	if procutil.Alive(verify.PID, verify.ProcStartedAt) {
		t.Fatal("verify command still running after cancel")
	}
	if s := execSummary(t, e, tk.ID); s != "agent:succeeded:0,verify:killed:0" {
		t.Fatalf("executions %s", s)
	}
}

func TestRecoverReRunsVerify(t *testing.T) {
	e := setup(t, 1)
	ctx := context.Background()
	e.setCommands(t, "", "test -f a.txt")
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=ok"})
	// A previous run finished the agent and crashed while verifying.
	ex, h := e.crashedRun(t, tk, task.Implementing)
	_, _ = h.Wait()
	_ = e.st.FinishExecution(ctx, ex.ID, store.ExecutionResult{Status: store.ExecSucceeded})
	if _, err := e.st.TransitionTask(ctx, tk.ID, store.Transition{From: task.Implementing, To: task.Verifying}); err != nil {
		t.Fatal(err)
	}
	stale := &store.Execution{TaskID: tk.ID, Attempt: 1, Phase: string(task.Verifying), Kind: kindVerify, Command: "test -f a.txt"}
	_ = e.st.CreateExecution(ctx, stale) // never got a PID: orphaned without signalling anything

	recoverNow(t, e)
	e.waitState(t, tk.ID, task.Completed)
	if s := execSummary(t, e, tk.ID); s != "agent:succeeded:0,verify:orphaned:0,verify:succeeded:0" {
		t.Fatalf("executions %s", s)
	}
}

func TestVerifyTimeout(t *testing.T) {
	e := setup(t, 1)
	e.setCommands(t, "", "sleep 30")
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=ok", TimeoutSec: 2})
	claim(t, e, tk)
	start := time.Now()
	got := e.waitState(t, tk.ID, task.Failed)
	if got.ErrorCode != task.ErrTimeout || time.Since(start) > 8*time.Second {
		t.Fatalf("task %+v after %v", got, time.Since(start))
	}
}
