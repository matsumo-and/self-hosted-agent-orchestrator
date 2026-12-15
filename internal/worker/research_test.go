package worker

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/store"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/task"
)

func stateEvents(t *testing.T, e *env, id string) []string {
	t.Helper()
	evs, err := e.st.ListTaskEvents(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, ev := range evs {
		if ev.To != "" {
			out = append(out, ev.To)
		}
	}
	return out
}

func TestResearchThenImplement(t *testing.T) {
	e := setup(t, 1)
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=ok", Research: true})
	claim(t, e, tk)
	got := e.waitState(t, tk.ID, task.Completed)

	if want := "PENDING,RESEARCHING,IMPLEMENTING,COMPLETED"; strings.Join(stateEvents(t, e, tk.ID), ",") != want {
		t.Fatalf("transitions %v, want %s", stateEvents(t, e, tk.ID), want)
	}
	if got.Plan != "PLAN: change a.txt" {
		t.Fatalf("plan %q", got.Plan)
	}
	// Cost of both phases is accumulated (0.05 research + 0.1234 implementation).
	if got.CostUSD < 0.1733 || got.CostUSD > 0.1735 {
		t.Fatalf("cost %v", got.CostUSD)
	}
	execs, _ := e.st.ListExecutions(context.Background(), tk.ID)
	if len(execs) != 2 || execs[0].Phase != string(task.Researching) || execs[1].Phase != string(task.Implementing) {
		t.Fatalf("executions %+v", execs)
	}
	for _, x := range execs {
		if x.Status != store.ExecSucceeded || x.AgentSessionID != got.AgentSessionID {
			t.Fatalf("execution %+v (session %s)", x, got.AgentSessionID)
		}
	}
	// Research is read-only; implementation resumes the same session.
	if !strings.Contains(execs[0].Command, "--permission-mode plan") || !strings.Contains(execs[0].Command, "--session-id "+got.AgentSessionID) {
		t.Fatalf("research command %s", execs[0].Command)
	}
	if !strings.Contains(execs[1].Command, "--permission-mode acceptEdits") || !strings.Contains(execs[1].Command, "--resume "+got.AgentSessionID) {
		t.Fatalf("implement command %s", execs[1].Command)
	}
	if _, err := os.Stat(filepath.Join(got.WorktreePath, "a.txt")); err != nil {
		t.Fatalf("implementation did not run in the worktree: %v", err)
	}
}

func TestResearchFailureStopsPipeline(t *testing.T) {
	e := setup(t, 1)
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_RESEARCH=fail", Research: true})
	claim(t, e, tk)
	got := e.waitState(t, tk.ID, task.Failed)
	if got.ErrorCode != task.ErrAgent || got.Plan != "" {
		t.Fatalf("task %+v", got)
	}
	execs, _ := e.st.ListExecutions(context.Background(), tk.ID)
	if len(execs) != 1 {
		t.Fatalf("implementation must not run after a failed research: %d executions", len(execs))
	}
}

func TestResearchMustNotModifyWorktree(t *testing.T) {
	e := setup(t, 1)
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_RESEARCH=write FAKE_MODE=ok", Research: true})
	claim(t, e, tk)
	got := e.waitState(t, tk.ID, task.Failed)
	if got.ErrorCode != task.ErrAgent || !strings.Contains(got.ErrorMessage, "research.txt") || got.Plan != "" {
		t.Fatalf("task %+v", got)
	}
	if execs, _ := e.st.ListExecutions(context.Background(), tk.ID); len(execs) != 1 {
		t.Fatalf("implementation must not run: %d executions", len(execs))
	}
}

func TestResearchTimeout(t *testing.T) {
	e := setup(t, 1)
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_RESEARCH=hang", Research: true, TimeoutSec: 1})
	claim(t, e, tk)
	got := e.waitState(t, tk.ID, task.Failed)
	if got.ErrorCode != task.ErrTimeout {
		t.Fatalf("task %+v", got)
	}
	if evs := stateEvents(t, e, tk.ID); strings.Join(evs, ",") != "PENDING,RESEARCHING,FAILED" {
		t.Fatalf("transitions %v", evs)
	}
}

func TestResearchBudgetHit(t *testing.T) {
	e := setup(t, 1)
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_RESEARCH=budget", Research: true})
	claim(t, e, tk)
	got := e.waitState(t, tk.ID, task.Failed)
	if got.ErrorCode != task.ErrBudgetExceeded || got.CostUSD != 0.3 {
		t.Fatalf("task %+v", got)
	}
	execs, _ := e.st.ListExecutions(context.Background(), tk.ID)
	// Research gets at most half of the remaining budget ($5).
	if len(execs) != 1 || !strings.Contains(execs[0].Command, "--max-budget-usd 2.50") {
		t.Fatalf("executions %+v", execs)
	}
}

func TestRetryClearsPlan(t *testing.T) {
	e := setup(t, 1)
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=fail", Research: true})
	claim(t, e, tk)
	if got := e.waitState(t, tk.ID, task.Failed); got.Plan == "" {
		t.Fatal("plan should be stored before implementation fails")
	}
	got, err := e.st.TransitionTask(context.Background(), tk.ID, store.Transition{From: task.Failed, To: task.Pending, Actor: store.ActorUser})
	if err != nil {
		t.Fatal(err)
	}
	if got.Plan != "" || got.State != task.Pending || !got.Research {
		t.Fatalf("retried %+v", got)
	}
}

func TestCancelDuringResearch(t *testing.T) {
	e := setup(t, 1)
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_RESEARCH=hang", Research: true})
	claim(t, e, tk)
	e.waitState(t, tk.ID, task.Researching)
	waitRunning(t, e, tk.ID)
	if _, err := e.mgr.Cancel(context.Background(), tk.ID, store.ActorUser); err != nil {
		t.Fatal(err)
	}
	e.waitState(t, tk.ID, task.Cancelled)
	execs, _ := e.st.ListExecutions(context.Background(), tk.ID)
	if len(execs) != 1 || execs[0].Status != store.ExecKilled {
		t.Fatalf("executions %+v", execs)
	}
}

func TestBudgetSpentByResearchStopsImplementation(t *testing.T) {
	e := setup(t, 1)
	// Research costs 0.05, leaving less than the minimum for implementation.
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=ok", Research: true, BudgetUSD: 0.055})
	claim(t, e, tk)
	got := e.waitState(t, tk.ID, task.Failed)
	if got.ErrorCode != task.ErrBudgetExceeded {
		t.Fatalf("task %+v", got)
	}
	execs, _ := e.st.ListExecutions(context.Background(), tk.ID)
	if len(execs) != 1 {
		t.Fatalf("executions %d", len(execs))
	}
}
