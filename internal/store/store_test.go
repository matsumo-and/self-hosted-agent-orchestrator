package store

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/events"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/task"
)

func newStore(t *testing.T) (*Store, *events.Bus) {
	t.Helper()
	bus := events.NewBus()
	s, err := Open(context.Background(), filepath.Join(t.TempDir(), "test.db"), bus)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, bus
}

func newTask(t *testing.T, s *Store) *task.Task {
	t.Helper()
	ctx := context.Background()
	repos, _ := s.ListRepositories(ctx)
	var repoID string
	if len(repos) > 0 {
		repoID = repos[0].ID
	} else {
		r := &task.Repository{Name: "o/r", LocalPath: "/tmp/r", DefaultBranch: "main"}
		if err := s.CreateRepository(ctx, r); err != nil {
			t.Fatal(err)
		}
		repoID = r.ID
	}
	tk := &task.Task{Title: "t", Instruction: "do", RepositoryID: repoID, Runtime: "claude-code", Source: "ui",
		BaseBranch: "main", MaxIterations: 3, TimeoutSec: 60, BudgetUSD: 1}
	if err := s.CreateTask(ctx, tk, ActorUser); err != nil {
		t.Fatal(err)
	}
	return tk
}

func TestMigrateIsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.db")
	for i := 0; i < 2; i++ {
		s, err := Open(context.Background(), path, nil)
		if err != nil {
			t.Fatal(err)
		}
		_ = s.Close()
	}
}

func TestRepositoryCRUD(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	r := &task.Repository{Name: "o/r", LocalPath: "/tmp/r", DefaultBranch: "main"}
	if err := s.CreateRepository(ctx, r); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateRepository(ctx, &task.Repository{Name: "o/r", LocalPath: "/tmp/other"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate name: got %v", err)
	}
	r.VerifyCommand = "make test"
	if err := s.UpdateRepository(ctx, r); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetRepository(ctx, r.ID)
	if err != nil || got.VerifyCommand != "make test" {
		t.Fatalf("got %+v %v", got, err)
	}
	newTask(t, s)
	if err := s.DeleteRepository(ctx, r.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("delete referenced repo: got %v", err)
	}
	if _, err := s.GetRepository(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("got %v", err)
	}
}

func TestTransitionLifecycle(t *testing.T) {
	s, bus := newStore(t)
	ctx := context.Background()
	ch, cancel := bus.Subscribe("", 16)
	defer cancel()

	tk := newTask(t, s)
	<-ch // created

	got, err := s.TransitionTask(ctx, tk.ID, Transition{From: task.Pending, To: task.Implementing, Actor: ActorSystem})
	if err != nil {
		t.Fatal(err)
	}
	if got.State != task.Implementing || got.StartedAt == nil || got.Version != 1 {
		t.Fatalf("unexpected %+v", got)
	}
	ev := (<-ch).(*events.TaskChanged)
	if ev.From != task.Pending || ev.Task.State != task.Implementing {
		t.Fatalf("event %+v", ev)
	}

	// stale "from" is a conflict
	if _, err := s.TransitionTask(ctx, tk.ID, Transition{From: task.Pending, To: task.Implementing}); !errors.Is(err, ErrConflict) {
		t.Fatalf("got %v", err)
	}
	// state machine violation
	var inv *task.ErrInvalidTransition
	if _, err := s.TransitionTask(ctx, tk.ID, Transition{From: task.Implementing, To: task.Pending}); !errors.As(err, &inv) {
		t.Fatalf("got %v", err)
	}

	got, err = s.TransitionTask(ctx, tk.ID, Transition{From: task.Implementing, To: task.Failed, ErrorCode: task.ErrTimeout, ErrorMessage: "too slow"})
	if err != nil {
		t.Fatal(err)
	}
	if got.FinishedAt == nil || got.ErrorCode != task.ErrTimeout {
		t.Fatalf("unexpected %+v", got)
	}

	got, err = s.TransitionTask(ctx, tk.ID, Transition{From: task.Failed, To: task.Pending, Actor: ActorUser})
	if err != nil {
		t.Fatal(err)
	}
	if got.Attempt != 2 || got.ErrorCode != "" || got.FinishedAt != nil || got.StartedAt != nil {
		t.Fatalf("retry did not reset: %+v", got)
	}

	evs, err := s.ListTaskEvents(ctx, tk.ID)
	if err != nil {
		t.Fatal(err)
	}
	var types []string
	for _, e := range evs {
		types = append(types, e.Type+":"+e.To)
	}
	want := "created:PENDING state_changed:IMPLEMENTING state_changed:FAILED state_changed:PENDING"
	if strings.Join(types, " ") != want {
		t.Fatalf("events = %v", types)
	}
}

func TestConcurrentClaimOnlyOneWins(t *testing.T) {
	s, _ := newStore(t)
	tk := newTask(t, s)
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.TransitionTask(context.Background(), tk.ID, Transition{From: task.Pending, To: task.Implementing}); err == nil {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("wins = %d", wins)
	}
}

func TestListTasksPaging(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	var ids []string
	for i := 0; i < 5; i++ {
		ids = append(ids, newTask(t, s).ID)
	}
	page, err := s.ListTasks(ctx, TaskFilter{Limit: 2})
	if err != nil || len(page) != 2 || page[0].ID != ids[4] {
		t.Fatalf("page1 %v %v", page, err)
	}
	page, _ = s.ListTasks(ctx, TaskFilter{Limit: 10, Before: page[1].ID})
	if len(page) != 3 || page[2].ID != ids[0] {
		t.Fatalf("page2 len=%d", len(page))
	}
	page, _ = s.ListTasks(ctx, TaskFilter{States: []task.State{task.Completed}})
	if len(page) != 0 {
		t.Fatalf("state filter len=%d", len(page))
	}
	pending, _ := s.PendingTasks(ctx, 10)
	if len(pending) != 5 || pending[0].ID != ids[0] {
		t.Fatal("pending order should be FIFO")
	}
}

func TestExecutionsAndLogs(t *testing.T) {
	s, bus := newStore(t)
	ctx := context.Background()
	tk := newTask(t, s)
	e := &Execution{TaskID: tk.ID, Attempt: 1, Phase: "IMPLEMENTING", Kind: "agent", Command: "claude -p"}
	if err := s.CreateExecution(ctx, e); err != nil {
		t.Fatal(err)
	}
	if err := s.SetExecutionProcess(ctx, e.ID, 123, 123, "Mon Dec 15 10:00:00 2026"); err != nil {
		t.Fatal(err)
	}
	running, _ := s.RunningExecutions(ctx)
	if len(running) != 1 || running[0].PID != 123 {
		t.Fatalf("running %+v", running)
	}

	ch, cancel := bus.Subscribe(tk.ID, 16)
	defer cancel()
	long := strings.Repeat("あ", MaxLogContent)
	err := s.AppendLogs(ctx, tk.ID, e.ID, []NewLogEntry{
		{TS: time.Now(), Stream: "stdout", Kind: "text", Content: "hello"},
		{TS: time.Now(), Stream: "stdout", Kind: "text", Content: long},
	})
	if err != nil {
		t.Fatal(err)
	}
	first := (<-ch).(*events.LogEntry)
	logs, _ := s.ListLogs(ctx, tk.ID, first.ID, 10)
	if len(logs) != 1 || !strings.HasSuffix(logs[0].Content, "[truncated]") {
		t.Fatalf("logs %d", len(logs))
	}

	code := 0
	cost := 0.5
	if err := s.FinishExecution(ctx, e.ID, ExecutionResult{Status: ExecSucceeded, ExitCode: &code, CostUSD: &cost}); err != nil {
		t.Fatal(err)
	}
	// finishing twice keeps the first result
	if err := s.FinishExecution(ctx, e.ID, ExecutionResult{Status: ExecFailed}); err != nil {
		t.Fatal(err)
	}
	execs, _ := s.ListExecutions(ctx, tk.ID)
	if execs[0].Status != ExecSucceeded || *execs[0].CostUSD != 0.5 || execs[0].FinishedAt == nil {
		t.Fatalf("exec %+v", execs[0])
	}
}

func TestPurgeLogsCoversAllTerminalStates(t *testing.T) {
	n := 0
	for _, s := range task.AllStates {
		if s.Terminal() {
			n++
		}
	}
	if n != 3 { // PurgeLogs lists COMPLETED, FAILED and CANCELLED explicitly
		t.Fatalf("terminal states changed (%d); update PurgeLogs", n)
	}
}

func TestExecColumnsAliasedInSync(t *testing.T) {
	var want []string
	for _, c := range strings.Split(execColumns, ",") {
		want = append(want, "e."+strings.TrimSpace(c))
	}
	if got := strings.Join(want, ", "); got != execColumnsE {
		t.Fatalf("execColumnsE out of sync:\n got  %s\n want %s", execColumnsE, got)
	}
}
