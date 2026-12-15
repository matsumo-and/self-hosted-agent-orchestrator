package worker

import (
	"context"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/gitwt"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/procutil"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/runtime"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/runtime/claudecode"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/store"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/task"
)

type env struct {
	st   *store.Store
	mgr  *Manager
	repo *task.Repository
	logs string
	wt   *gitwt.Manager
	rt   runtime.Runtime
}

func setup(t *testing.T, maxWorkers int) *env {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	// The fake CLI keeps per-session state in TMPDIR (passed through to agents).
	t.Setenv("TMPDIR", t.TempDir())
	st, err := store.Open(ctx, filepath.Join(dir, "db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	repoDir := filepath.Join(dir, "repo")
	_ = os.Mkdir(repoDir, 0o755)
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"-c", "user.email=t@e", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "i"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
	}
	repo := &task.Repository{Name: "o/r", LocalPath: repoDir, DefaultBranch: "main"}
	if err := st.CreateRepository(ctx, repo); err != nil {
		t.Fatal(err)
	}
	wt, err := gitwt.New(filepath.Join(dir, "worktrees"))
	if err != nil {
		t.Fatal(err)
	}
	bin, _ := filepath.Abs("../runtime/claudecode/testdata/fake-claude.sh")
	rt := claudecode.New(bin, "", nil)
	mgr := NewManager(Config{
		Store: st, Worktrees: wt, Runtimes: []runtime.Runtime{rt},
		LogsDir: filepath.Join(dir, "logs"), MaxWorkers: maxWorkers, StopGrace: 300 * time.Millisecond,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	t.Cleanup(func() { _ = mgr.Shutdown(context.Background()) })
	return &env{st: st, mgr: mgr, repo: repo, logs: filepath.Join(dir, "logs"), wt: wt, rt: rt}
}

func (e *env) newTask(t *testing.T, instruction string, timeoutSec int) *task.Task {
	t.Helper()
	return e.createTask(t, &task.Task{Instruction: instruction, TimeoutSec: timeoutSec})
}

// createTask fills in defaults for the fields tk leaves empty.
func (e *env) createTask(t *testing.T, tk *task.Task) *task.Task {
	t.Helper()
	tk.Title, tk.RepositoryID, tk.Runtime, tk.Source, tk.BaseBranch = "Fix things", e.repo.ID, claudecode.Name, "test", "main"
	tk.MaxIterations = 1
	if tk.TimeoutSec == 0 {
		tk.TimeoutSec = 30
	}
	if tk.BudgetUSD == 0 {
		tk.BudgetUSD = 5
	}
	if err := e.st.CreateTask(context.Background(), tk, store.ActorUser); err != nil {
		t.Fatal(err)
	}
	return tk
}

func (e *env) waitState(t *testing.T, id string, want task.State) *task.Task {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		got, err := e.st.GetTask(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if got.State == want {
			return got
		}
		time.Sleep(30 * time.Millisecond)
	}
	got, _ := e.st.GetTask(context.Background(), id)
	t.Fatalf("task %s state = %s (%s), want %s", id, got.State, got.ErrorMessage, want)
	return nil
}

func claim(t *testing.T, e *env, tk *task.Task) {
	t.Helper()
	ok, err := e.mgr.TryClaim(context.Background(), tk)
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
}

func TestSuccessfulRun(t *testing.T) {
	e := setup(t, 1)
	tk := e.newTask(t, "FAKE_MODE=ok", 30)
	claim(t, e, tk)
	got := e.waitState(t, tk.ID, task.Completed)

	if got.CostUSD != 0.1234 || got.Branch == "" || got.AgentSessionID == "" || got.FinishedAt == nil {
		t.Fatalf("task %+v", got)
	}
	if !strings.HasPrefix(got.Branch, "agent/"+strings.ToLower(tk.ID)+"-1-fix-things") {
		t.Fatalf("branch %s", got.Branch)
	}
	// the agent ran inside the worktree, not the original checkout
	if b, err := os.ReadFile(filepath.Join(got.WorktreePath, "a.txt")); err != nil || string(b) != "changed\n" {
		t.Fatalf("worktree file: %q %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(e.repo.LocalPath, "a.txt")); err == nil {
		t.Fatal("agent wrote into the main checkout")
	}
	execs, _ := e.st.ListExecutions(context.Background(), tk.ID)
	if len(execs) != 1 || execs[0].Status != store.ExecSucceeded || execs[0].PID == 0 || execs[0].ProcStartedAt == "" {
		t.Fatalf("execs %+v", execs[0])
	}
	logs, _ := e.st.ListLogs(context.Background(), tk.ID, 0, 100)
	var kinds []string
	for _, l := range logs {
		// stdout and stderr are followed concurrently, so only stdout order is fixed.
		if l.Stream == "stdout" {
			kinds = append(kinds, l.Kind)
		}
	}
	if len(kinds) == 0 || !strings.Contains(strings.Join(kinds, ","), "system,text,tool_use") || kinds[len(kinds)-1] != "result" {
		t.Fatalf("log kinds %v", kinds)
	}
	if e.mgr.Running() != 0 {
		t.Fatal("worker slot not released")
	}
}

func TestFailureAndBudget(t *testing.T) {
	e := setup(t, 2)
	fail := e.newTask(t, "FAKE_MODE=fail", 30)
	budget := e.newTask(t, "FAKE_MODE=budget", 30)
	claim(t, e, fail)
	claim(t, e, budget)
	if got := e.waitState(t, fail.ID, task.Failed); got.ErrorCode != task.ErrAgent || got.ErrorMessage != "boom" {
		t.Fatalf("fail %+v", got)
	}
	if got := e.waitState(t, budget.ID, task.Failed); got.ErrorCode != task.ErrBudgetExceeded || got.CostUSD != 1.5 {
		t.Fatalf("budget %+v", got)
	}
}

func TestCancelRunningTask(t *testing.T) {
	e := setup(t, 1)
	tk := e.newTask(t, "FAKE_MODE=hang", 30)
	claim(t, e, tk)
	waitRunning(t, e, tk.ID)
	if _, err := e.mgr.Cancel(context.Background(), tk.ID, store.ActorUser); err != nil {
		t.Fatal(err)
	}
	got := e.waitState(t, tk.ID, task.Cancelled)
	if !got.CancelRequested {
		t.Fatal("cancel flag not recorded")
	}
	execs, _ := e.st.ListExecutions(context.Background(), tk.ID)
	if execs[0].Status != store.ExecKilled || procutil.Alive(execs[0].PID, execs[0].ProcStartedAt) {
		t.Fatalf("exec %+v", execs[0])
	}
}

func TestCancelPendingTask(t *testing.T) {
	e := setup(t, 1)
	tk := e.newTask(t, "FAKE_MODE=ok", 30)
	got, err := e.mgr.Cancel(context.Background(), tk.ID, store.ActorUser)
	if err != nil || got.State != task.Cancelled {
		t.Fatalf("%v %v", got, err)
	}
	if ok, _ := e.mgr.TryClaim(context.Background(), tk); ok {
		t.Fatal("cancelled task must not be claimable")
	}
	if _, err := e.mgr.Cancel(context.Background(), tk.ID, store.ActorUser); err == nil {
		t.Fatal("cancelling a cancelled task must fail")
	}
}

func TestTimeout(t *testing.T) {
	e := setup(t, 1)
	tk := e.newTask(t, "FAKE_MODE=hang", 1)
	claim(t, e, tk)
	got := e.waitState(t, tk.ID, task.Failed)
	if got.ErrorCode != task.ErrTimeout {
		t.Fatalf("%+v", got)
	}
}

func TestConcurrencyLimit(t *testing.T) {
	e := setup(t, 1)
	a := e.newTask(t, "FAKE_MODE=hang", 30)
	b := e.newTask(t, "FAKE_MODE=ok", 30)
	claim(t, e, a)
	if ok, _ := e.mgr.TryClaim(context.Background(), b); ok {
		t.Fatal("second task must wait for a free slot")
	}
	if got, _ := e.st.GetTask(context.Background(), b.ID); got.State != task.Pending {
		t.Fatalf("b state %s", got.State)
	}
}

func TestRecoveryStopsOrphanAndFailsTask(t *testing.T) {
	e := setup(t, 1)
	ctx := context.Background()
	tk := e.newTask(t, "x", 30)
	// Simulate a crash: task IMPLEMENTING with a live agent process and no worker.
	if _, err := e.st.TransitionTask(ctx, tk.ID, store.Transition{From: task.Pending, To: task.Implementing}); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	p, err := procutil.Start(procutil.Spec{Path: "/bin/sh", Args: []string{"-c", "sleep 30"}, Dir: dir, Env: []string{"PATH=/bin:/usr/bin"},
		StdoutPath: filepath.Join(dir, "o"), StderrPath: filepath.Join(dir, "e")})
	if err != nil {
		t.Fatal(err)
	}
	ex := &store.Execution{TaskID: tk.ID, Attempt: 1, Phase: "IMPLEMENTING", Kind: "agent", Command: "x"}
	_ = e.st.CreateExecution(ctx, ex)
	_ = e.st.SetExecutionProcess(ctx, ex.ID, p.PID, p.PGID, p.StartedAt)

	// A second execution whose PID was reused by an unrelated process must not be killed.
	bystander, _ := procutil.Start(procutil.Spec{Path: "/bin/sh", Args: []string{"-c", "sleep 30"}, Dir: dir, Env: []string{"PATH=/bin:/usr/bin"},
		StdoutPath: filepath.Join(dir, "o2"), StderrPath: filepath.Join(dir, "e2")})
	defer bystander.Stop(time.Second)
	ex2 := &store.Execution{TaskID: tk.ID, Attempt: 1, Phase: "IMPLEMENTING", Kind: "agent", Command: "x"}
	_ = e.st.CreateExecution(ctx, ex2)
	_ = e.st.SetExecutionProcess(ctx, ex2.ID, bystander.PID, bystander.PGID, "Thu Jan  1 00:00:00 1970")

	if err := e.mgr.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("orphaned agent not stopped")
	}
	if !procutil.Alive(bystander.PID, bystander.StartedAt) {
		t.Fatal("unrelated process with reused PID was killed")
	}
	got, _ := e.st.GetTask(ctx, tk.ID)
	if got.State != task.Failed || got.ErrorCode != task.ErrOrchestratorRestart {
		t.Fatalf("%+v", got)
	}
	execs, _ := e.st.ListExecutions(ctx, tk.ID)
	for _, x := range execs {
		if x.Status != store.ExecOrphaned {
			t.Fatalf("exec %s status %s", x.ID, x.Status)
		}
	}
}

func TestShutdownFailsRunningTasks(t *testing.T) {
	e := setup(t, 1)
	tk := e.newTask(t, "FAKE_MODE=hang", 30)
	claim(t, e, tk)
	waitRunning(t, e, tk.ID)
	if err := e.mgr.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, _ := e.st.GetTask(context.Background(), tk.ID)
	if got.State != task.Failed || got.ErrorCode != task.ErrOrchestratorRestart {
		t.Fatalf("%+v", got)
	}
}

func waitRunning(t *testing.T, e *env, id string) {
	t.Helper()
	for i := 0; i < 200; i++ {
		execs, _ := e.st.ListExecutions(context.Background(), id)
		if len(execs) > 0 && execs[0].PID > 0 {
			time.Sleep(100 * time.Millisecond) // let the fake reach its sleep
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("agent never started")
}

func TestRedact(t *testing.T) {
	in := "token ghp_" + strings.Repeat("a", 36) + " and Authorization: Bearer abcdefghijklmnopqrstuvwxyz and sk-ant-api03-" + strings.Repeat("b", 30)
	out := Redact(in)
	if strings.Contains(out, "aaaa") || strings.Contains(out, "bbbb") || strings.Contains(out, "abcdefghijklmnop") {
		t.Fatalf("not redacted: %s", out)
	}
	if !strings.Contains(out, "Authorization: Bearer [REDACTED]") {
		t.Fatalf("prefix lost: %s", out)
	}
}
