package schedule

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/store"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/task"
)

func TestRunnerFiresOnceAndSkipsOverlap(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	repo := &task.Repository{Name: "r", LocalPath: "/r", DefaultBranch: "develop"}
	if err := st.CreateRepository(ctx, repo); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 15, 9, 0, 30, 0, time.Local)
	first := now.Add(-time.Hour) // due, and missed runs since then are not made up
	sc := &store.Schedule{RepositoryID: repo.ID, Title: "nightly", Instruction: "check deps", Cron: "*/10 * * * *",
		Enabled: true, TimeoutSec: 600, BudgetUSD: 1, MaxIterations: 1, NextRunAt: &first}
	if err := st.CreateSchedule(ctx, sc); err != nil {
		t.Fatal(err)
	}
	wakes := 0
	r := &Runner{Store: st, Runtime: "claude-code", Wake: func() { wakes++ }, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now: func() time.Time { return now }}

	if n, err := r.Tick(ctx); n != 1 || err != nil || wakes != 1 {
		t.Fatalf("first tick: %d %v wakes=%d", n, err, wakes)
	}
	got, _ := st.GetSchedule(ctx, sc.ID)
	want := time.Date(2026, 12, 15, 9, 10, 0, 0, time.Local)
	if got.NextRunAt == nil || !got.NextRunAt.Equal(want) || got.LastTaskID == "" {
		t.Fatalf("schedule after fire: next %v last %q", got.NextRunAt, got.LastTaskID)
	}
	tk, _ := st.GetTask(ctx, got.LastTaskID)
	if tk.Source != "schedule" || tk.BaseBranch != "develop" || tk.Title != "nightly" || tk.State != task.Pending {
		t.Fatalf("task %+v", tk)
	}
	if n, _ := r.Tick(ctx); n != 0 {
		t.Fatal("not due again yet")
	}

	// Next run while the previous task is still pending: skipped, not queued.
	now = want.Add(time.Second)
	if n, _ := r.Tick(ctx); n != 0 {
		t.Fatal("overlapping run must be skipped")
	}
	got, _ = st.GetSchedule(ctx, sc.ID)
	if got.LastTaskID != tk.ID || !got.NextRunAt.Equal(want.Add(10*time.Minute)) {
		t.Fatalf("skip must advance the schedule: %v %q", got.NextRunAt, got.LastTaskID)
	}

	// Once it finished, the next run creates a new task.
	if _, err := st.TransitionTask(ctx, tk.ID, store.Transition{From: task.Pending, To: task.Cancelled, Actor: "test"}); err != nil {
		t.Fatal(err)
	}
	now = want.Add(10*time.Minute + time.Second)
	if n, _ := r.Tick(ctx); n != 1 {
		t.Fatal("run after the previous task finished")
	}

	// A disabled schedule never fires.
	got, _ = st.GetSchedule(ctx, sc.ID)
	got.Enabled = false
	_ = st.UpdateSchedule(ctx, got)
	now = now.Add(time.Hour)
	if n, _ := r.Tick(ctx); n != 0 {
		t.Fatal("disabled schedule fired")
	}
}

func TestFireScheduleIsClaimedOnce(t *testing.T) {
	ctx := context.Background()
	st, _ := store.Open(ctx, filepath.Join(t.TempDir(), "db"), nil)
	defer st.Close()
	repo := &task.Repository{Name: "r", LocalPath: "/r", DefaultBranch: "main"}
	_ = st.CreateRepository(ctx, repo)
	due := time.Now().Add(-time.Minute)
	sc := &store.Schedule{RepositoryID: repo.ID, Title: "t", Instruction: "i", Cron: "* * * * *", Enabled: true,
		TimeoutSec: 60, BudgetUSD: 1, MaxIterations: 1, NextRunAt: &due}
	_ = st.CreateSchedule(ctx, sc)
	next := time.Now().Add(time.Minute)
	mk := func() *task.Task {
		return &task.Task{Title: "t", Instruction: "i", RepositoryID: repo.ID, Runtime: "r", BaseBranch: "main", MaxIterations: 1, TimeoutSec: 60, BudgetUSD: 1}
	}
	if err := st.FireSchedule(ctx, sc, &next, mk()); err != nil {
		t.Fatal(err)
	}
	// A second caller holding the same (stale) schedule must not create another task.
	if err := st.FireSchedule(ctx, sc, &next, mk()); err == nil {
		t.Fatal("second fire must conflict")
	}
	tasks, _ := st.ListTasks(ctx, store.TaskFilter{Limit: 10})
	if len(tasks) != 1 {
		t.Fatalf("%d tasks created", len(tasks))
	}
}
