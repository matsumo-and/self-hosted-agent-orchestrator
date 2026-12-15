package retention

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/store"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/task"
)

type fixture struct {
	st   *store.Store
	logs string
	repo *task.Repository
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(context.Background(), filepath.Join(dir, "db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	repo := &task.Repository{Name: "o/r", LocalPath: dir, DefaultBranch: "main"}
	if err := st.CreateRepository(context.Background(), repo); err != nil {
		t.Fatal(err)
	}
	return &fixture{st: st, logs: filepath.Join(dir, "logs"), repo: repo}
}

// finishedTask creates a task that ran one execution (with raw files and a
// log entry) and ended in final.
func (f *fixture) finishedTask(t *testing.T, final task.State) (*task.Task, *store.Execution) {
	t.Helper()
	ctx := context.Background()
	tk := &task.Task{Title: "t", Instruction: "x", RepositoryID: f.repo.ID, Runtime: "claude-code", Source: "test",
		BaseBranch: "main", MaxIterations: 1, TimeoutSec: 60, BudgetUSD: 1}
	if err := f.st.CreateTask(ctx, tk, store.ActorUser); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.TransitionTask(ctx, tk.ID, store.Transition{From: task.Pending, To: task.Implementing}); err != nil {
		t.Fatal(err)
	}
	ex := f.execution(t, tk.ID)
	if err := f.st.FinishExecution(ctx, ex.ID, store.ExecutionResult{Status: store.ExecFailed}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.TransitionTask(ctx, tk.ID, store.Transition{From: task.Implementing, To: final, ErrorCode: task.ErrAgent}); err != nil {
		t.Fatal(err)
	}
	return tk, ex
}

func (f *fixture) execution(t *testing.T, taskID string) *store.Execution {
	t.Helper()
	ctx := context.Background()
	id := store.NewID()
	dir := filepath.Join(f.logs, taskID)
	_ = os.MkdirAll(dir, 0o750)
	ex := &store.Execution{ID: id, TaskID: taskID, Attempt: 1, Phase: "IMPLEMENTING", Kind: "agent", Command: "x", LogPath: filepath.Join(dir, id+".ndjson")}
	for _, p := range []string{ex.LogPath, store.StderrPath(ex.LogPath)} {
		if err := os.WriteFile(p, []byte("line\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.st.CreateExecution(ctx, ex); err != nil {
		t.Fatal(err)
	}
	if err := f.st.AppendLogs(ctx, taskID, id, []store.NewLogEntry{{TS: time.Now(), Stream: "stdout", Kind: "text", Content: "hello", Offset: 5}}); err != nil {
		t.Fatal(err)
	}
	return ex
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func TestSweepPurgesOnlyOldFinishedTasks(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	old, oldExec := f.finishedTask(t, task.Failed)
	fresh, freshExec := f.finishedTask(t, task.Completed)

	// Put the cutoff between the two tasks' finish times: only the first is old enough.
	a, _ := f.st.GetTask(ctx, old.ID)
	b, _ := f.st.GetTask(ctx, fresh.ID)
	if !b.FinishedAt.After(*a.FinishedAt) {
		t.Fatal("finish times are not ordered")
	}
	keep := 30 * 24 * time.Hour
	cutoff := a.FinishedAt.Add(b.FinishedAt.Sub(*a.FinishedAt) / 2)
	sw := &Sweeper{Store: f.st, LogsDir: f.logs, Keep: keep, Now: func() time.Time { return cutoff.Add(keep) }}
	old = a

	n, err := sw.Sweep(ctx)
	if err != nil || n != 1 {
		t.Fatalf("swept %d, %v", n, err)
	}
	if exists(oldExec.LogPath) || exists(store.StderrPath(oldExec.LogPath)) {
		t.Fatal("old raw logs should be gone")
	}
	if !exists(filepath.Dir(oldExec.LogPath)) {
		t.Fatal("the task's log directory is kept (a retry may be writing into it)")
	}
	if !exists(freshExec.LogPath) {
		t.Fatal("recent logs must be kept")
	}
	got, _ := f.st.GetTask(ctx, old.ID)
	if got.LogsPurgedAt == nil || got.Version <= old.Version {
		t.Fatalf("task not marked purged (version must increase): %+v", got)
	}
	if logs, _ := f.st.ListLogs(ctx, old.ID, 0, 100); len(logs) != 0 {
		t.Fatalf("log entries left: %d", len(logs))
	}
	if logs, _ := f.st.ListLogs(ctx, fresh.ID, 0, 100); len(logs) != 1 {
		t.Fatalf("recent log entries: %d", len(logs))
	}
	if execs, _ := f.st.ListExecutions(ctx, old.ID); len(execs) != 1 || execs[0].LogPath != "" {
		t.Fatalf("execution record must stay, without a log path: %+v", execs)
	}
	// Nothing left to do on the next run.
	if n, _ := sw.Sweep(ctx); n != 0 {
		t.Fatalf("second sweep purged %d", n)
	}
}

func TestSweepKeepsNewAttemptLogs(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	tk, oldExec := f.finishedTask(t, task.Failed)
	// Retried: a new attempt is running and writing to the same task directory.
	if _, err := f.st.TransitionTask(ctx, tk.ID, store.Transition{From: task.Failed, To: task.Pending}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.TransitionTask(ctx, tk.ID, store.Transition{From: task.Pending, To: task.Implementing}); err != nil {
		t.Fatal(err)
	}
	live := f.execution(t, tk.ID)

	sw := &Sweeper{Store: f.st, LogsDir: f.logs, Keep: time.Hour, Now: func() time.Time { return time.Now().Add(48 * time.Hour) }}
	if n, err := sw.Sweep(ctx); err != nil || n != 0 {
		t.Fatalf("an active task must not be purged: %d %v", n, err)
	}
	if !exists(oldExec.LogPath) || !exists(live.LogPath) {
		t.Fatal("logs of an active task were deleted")
	}
}

func TestSweepNeverDeletesOutsideLogsDir(t *testing.T) {
	f := newFixture(t)
	outside := filepath.Join(t.TempDir(), "keep.ndjson")
	_ = os.WriteFile(outside, []byte("x"), 0o600)
	sw := &Sweeper{Store: f.st, LogsDir: f.logs}
	sw.removeFiles(store.PurgedLogs{TaskID: "x", Files: []string{outside, filepath.Join(f.logs, "..", "escape")}})
	if !exists(outside) {
		t.Fatal("deleted a file outside the logs dir")
	}
}

func TestSweepDisabled(t *testing.T) {
	f := newFixture(t)
	f.finishedTask(t, task.Failed)
	sw := &Sweeper{Store: f.st, LogsDir: f.logs, Keep: 0, Now: func() time.Time { return time.Now().Add(1000 * time.Hour) }}
	if n, err := sw.Sweep(context.Background()); n != 0 || err != nil {
		t.Fatalf("disabled sweep purged %d, %v", n, err)
	}
}

func TestSweepSkipsTaskWithStuckRunningExecution(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	// More than one batch of terminal tasks whose execution is still marked
	// running (its finish was never recorded).
	for i := 0; i < batch+5; i++ {
		tk := &task.Task{Title: "t", Instruction: "x", RepositoryID: f.repo.ID, Runtime: "claude-code", Source: "test",
			BaseBranch: "main", MaxIterations: 1, TimeoutSec: 60, BudgetUSD: 1}
		if err := f.st.CreateTask(ctx, tk, store.ActorUser); err != nil {
			t.Fatal(err)
		}
		_, _ = f.st.TransitionTask(ctx, tk.ID, store.Transition{From: task.Pending, To: task.Implementing})
		f.execution(t, tk.ID) // left running
		_, _ = f.st.TransitionTask(ctx, tk.ID, store.Transition{From: task.Implementing, To: task.Failed, ErrorCode: task.ErrAgent})
	}
	sw := &Sweeper{Store: f.st, LogsDir: f.logs, Keep: time.Hour, Now: func() time.Time { return time.Now().Add(48 * time.Hour) }}
	done := make(chan struct{})
	var n int
	go func() { n, _ = sw.Sweep(ctx); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("sweep did not terminate")
	}
	if n != 0 {
		t.Fatalf("purged %d tasks with a running execution", n)
	}
}

func TestRetryAfterPurgeKeepsNewLogs(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	tk, _ := f.finishedTask(t, task.Failed)
	sw := &Sweeper{Store: f.st, LogsDir: f.logs, Keep: time.Hour, Now: func() time.Time { return time.Now().Add(48 * time.Hour) }}
	if n, err := sw.Sweep(ctx); n != 1 || err != nil {
		t.Fatalf("sweep %d %v", n, err)
	}
	if _, err := f.st.TransitionTask(ctx, tk.ID, store.Transition{From: task.Failed, To: task.Pending}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.TransitionTask(ctx, tk.ID, store.Transition{From: task.Pending, To: task.Implementing}); err != nil {
		t.Fatal(err)
	}
	live := f.execution(t, tk.ID) // the retry writes into the kept directory
	got, _ := f.st.GetTask(ctx, tk.ID)
	if got.LogsPurgedAt == nil {
		t.Fatal("logs_purged_at should survive a retry")
	}
	if logs, _ := f.st.ListLogs(ctx, tk.ID, 0, 100); len(logs) != 1 || !exists(live.LogPath) {
		t.Fatalf("new attempt's logs missing: %d entries", len(logs))
	}
}
