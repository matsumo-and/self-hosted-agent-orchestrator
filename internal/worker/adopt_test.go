package worker

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/procutil"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/runtime"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/store"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/task"
)

// crashedRun reproduces what a previous orchestrator process leaves behind
// when it dies mid-phase: the task in phase, its worktree, and a running
// execution record for an agent this test starts directly (no worker).
func (e *env) crashedRun(t *testing.T, tk *task.Task, phase task.State) (*store.Execution, runtime.Handle) {
	t.Helper()
	ctx := context.Background()
	if _, err := e.st.TransitionTask(ctx, tk.ID, store.Transition{From: task.Pending, To: phase}); err != nil {
		t.Fatal(err)
	}
	wt, err := e.wt.Create(ctx, e.repo.LocalPath, tk.ID+"-1", "agent/"+strings.ToLower(tk.ID), "main")
	if err != nil {
		t.Fatal(err)
	}
	sid := uuid.NewString()
	if err := e.st.SetTaskWorkspace(ctx, tk.ID, store.TaskWorkspace{Branch: wt.Branch, WorktreePath: wt.Path, AgentSessionID: sid}); err != nil {
		t.Fatal(err)
	}
	mode := runtime.ModeEdit
	if phase == task.Researching {
		mode = runtime.ModeReadOnly
	}
	execID := store.NewID()
	_ = os.MkdirAll(filepath.Join(e.logs, tk.ID), 0o750)
	spec := runtime.RunSpec{WorkDir: wt.Path, Prompt: tk.Instruction, SessionID: sid, Mode: mode, MaxBudgetUSD: 5,
		StdoutPath: filepath.Join(e.logs, tk.ID, execID+".ndjson"), StderrPath: filepath.Join(e.logs, tk.ID, execID+".stderr.log")}
	h, err := e.rt.Start(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	go func() { // the dead orchestrator's reader; nobody persists these events
		for range h.Events() {
		}
	}()
	ex := &store.Execution{ID: execID, TaskID: tk.ID, Attempt: 1, Phase: string(phase), Kind: "agent",
		Command: e.rt.CommandLine(spec), LogPath: spec.StdoutPath, AgentSessionID: sid}
	if err := e.st.CreateExecution(ctx, ex); err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetExecutionProcess(ctx, execID, h.PID(), h.PGID(), h.ProcStartedAt()); err != nil {
		t.Fatal(err)
	}
	ex.PID, ex.PGID, ex.ProcStartedAt = h.PID(), h.PGID(), h.ProcStartedAt()
	return ex, h
}

func recoverNow(t *testing.T, e *env) {
	t.Helper()
	if err := e.mgr.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestAdoptLiveAgent(t *testing.T) {
	e := setup(t, 1)
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=slow"})
	ex, _ := e.crashedRun(t, tk, task.Implementing)
	time.Sleep(200 * time.Millisecond)
	if !procutil.Alive(ex.PID, ex.ProcStartedAt) {
		t.Fatal("agent should still be running before recovery")
	}
	recoverNow(t, e)
	if e.mgr.Running() != 1 {
		t.Fatalf("adopted agent should hold a worker slot, running=%d", e.mgr.Running())
	}
	got := e.waitState(t, tk.ID, task.Completed)
	if got.CostUSD != 0.1234 {
		t.Fatalf("cost %v", got.CostUSD)
	}
	execs, _ := e.st.ListExecutions(context.Background(), tk.ID)
	if len(execs) != 1 || execs[0].Status != store.ExecSucceeded || execs[0].ExitCode == nil || *execs[0].ExitCode != -1 {
		t.Fatalf("executions %+v", execs)
	}
}

func TestAdoptFinishedAgentAppliesResultWithoutDuplicateLogs(t *testing.T) {
	e := setup(t, 1)
	ctx := context.Background()
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=ok"})
	ex, h := e.crashedRun(t, tk, task.Implementing)
	if _, err := h.Wait(); err != nil {
		t.Fatal(err)
	}
	// The previous run persisted the first stdout line (the init event) before dying.
	raw, err := os.ReadFile(ex.LogPath)
	if err != nil {
		t.Fatal(err)
	}
	first := int64(strings.IndexByte(string(raw), '\n') + 1)
	if err := e.st.AppendLogs(ctx, tk.ID, ex.ID, []store.NewLogEntry{{TS: time.Now(), Stream: "stdout", Kind: "system", Content: "init", Offset: first}}); err != nil {
		t.Fatal(err)
	}

	// The scheduler callback must be safe to call as soon as Recover adopts.
	var freed atomic.Int32
	e.mgr.onFree = func() { freed.Add(1) }
	recoverNow(t, e)
	got := e.waitState(t, tk.ID, task.Completed)
	waitFor(t, func() bool { return freed.Load() == 1 })
	if got.CostUSD != 0.1234 || got.ErrorCode != "" {
		t.Fatalf("task %+v", got)
	}
	logs, _ := e.st.ListLogs(ctx, tk.ID, 0, 1000)
	kinds := map[string]int{}
	for _, l := range logs {
		kinds[l.Kind]++
	}
	if kinds["system"] != 1 || kinds["result"] != 1 || kinds["raw"] != 1 {
		t.Fatalf("logs by kind %v (the persisted line must not be re-emitted, the rest must be)", kinds)
	}
	execs, _ := e.st.ListExecutions(ctx, tk.ID)
	if execs[0].StdoutOffset != int64(len(raw)) {
		t.Fatalf("stdout offset %d, file %d", execs[0].StdoutOffset, len(raw))
	}
	if fi, _ := os.Stat(stderrPath(ex.LogPath)); execs[0].StderrOffset != fi.Size() {
		t.Fatalf("stderr offset %d, file %d", execs[0].StderrOffset, fi.Size())
	}

	// Recovering again (e.g. a second crash) must neither re-add the cost nor re-emit logs.
	if err := e.mgr.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	again, _ := e.st.GetTask(ctx, tk.ID)
	if logs2, _ := e.st.ListLogs(ctx, tk.ID, 0, 1000); again.CostUSD != 0.1234 || len(logs2) != len(logs) {
		t.Fatalf("second recovery changed the task: cost %v, logs %d -> %d", again.CostUSD, len(logs), len(logs2))
	}
}

func TestAdoptResearchContinuesToImplementation(t *testing.T) {
	e := setup(t, 1)
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=ok", Research: true})
	_, h := e.crashedRun(t, tk, task.Researching)
	_, _ = h.Wait()
	recoverNow(t, e)
	got := e.waitState(t, tk.ID, task.Completed)
	if got.Plan != "PLAN: change a.txt" {
		t.Fatalf("plan %q", got.Plan)
	}
	execs, _ := e.st.ListExecutions(context.Background(), tk.ID)
	if len(execs) != 2 || execs[1].Phase != string(task.Implementing) || !strings.Contains(execs[1].Command, "--resume "+got.AgentSessionID) {
		t.Fatalf("executions %+v", execs)
	}
}

func TestAdoptDeadAgentWithoutResult(t *testing.T) {
	e := setup(t, 1)
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=noresult"})
	_, h := e.crashedRun(t, tk, task.Implementing)
	_, _ = h.Wait()
	recoverNow(t, e)
	got := e.waitState(t, tk.ID, task.Failed)
	if got.ErrorCode != task.ErrOrchestratorRestart {
		t.Fatalf("task %+v", got)
	}
}

func TestAdoptedAgentFailingLaterKeepsAgentError(t *testing.T) {
	e := setup(t, 1)
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=hang"})
	ex, _ := e.crashedRun(t, tk, task.Implementing)
	time.Sleep(200 * time.Millisecond)
	recoverNow(t, e)
	// The adopted agent dies on its own, without a result.
	_ = syscall.Kill(-ex.PGID, syscall.SIGKILL)
	got := e.waitState(t, tk.ID, task.Failed)
	if got.ErrorCode != task.ErrAgent {
		t.Fatalf("task %+v", got)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if cond() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("condition not met")
}

func TestAdoptHonoursCancelRequest(t *testing.T) {
	e := setup(t, 1)
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=hang"})
	ex, _ := e.crashedRun(t, tk, task.Implementing)
	if err := e.st.RequestCancel(context.Background(), tk.ID, store.ActorUser); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	recoverNow(t, e)
	e.waitState(t, tk.ID, task.Cancelled)
	if procutil.Alive(ex.PID, ex.ProcStartedAt) {
		t.Fatal("cancelled agent still running")
	}
}

func TestAdoptKeepsTaskTimeout(t *testing.T) {
	e := setup(t, 1)
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=hang", TimeoutSec: 1})
	ex, _ := e.crashedRun(t, tk, task.Implementing)
	time.Sleep(1100 * time.Millisecond) // the limit passed while "down"
	recoverNow(t, e)
	got := e.waitState(t, tk.ID, task.Failed)
	if got.ErrorCode != task.ErrTimeout || procutil.Alive(ex.PID, ex.ProcStartedAt) {
		t.Fatalf("task %+v", got)
	}
}

func TestAdoptRejectsStaleExecution(t *testing.T) {
	e := setup(t, 1)
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=hang", Research: true})
	ex, _ := e.crashedRun(t, tk, task.Researching)
	// The task moved on (to IMPLEMENTING) but the old research execution is still marked running.
	if _, err := e.st.TransitionTask(context.Background(), tk.ID, store.Transition{From: task.Researching, To: task.Implementing}); err != nil {
		t.Fatal(err)
	}
	recoverNow(t, e)
	got := e.waitState(t, tk.ID, task.Failed)
	if got.ErrorCode != task.ErrOrchestratorRestart || procutil.Alive(ex.PID, ex.ProcStartedAt) {
		t.Fatalf("task %+v", got)
	}
	execs, _ := e.st.ListExecutions(context.Background(), tk.ID)
	if execs[0].Status != store.ExecOrphaned {
		t.Fatalf("exec %+v", execs[0])
	}
}
