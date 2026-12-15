package worker

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/store"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/task"
)

// otherRepo registers a second repository and returns it.
func (e *env) otherRepo(t *testing.T) *task.Repository {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "other")
	_ = os.Mkdir(dir, 0o755)
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"-c", "user.email=t@e", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "i"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
	}
	r := &task.Repository{Name: "o/other", LocalPath: dir, DefaultBranch: "main"}
	if err := e.st.CreateRepository(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestRepositoryConcurrencyLimit(t *testing.T) {
	e := setup(t, 3)
	e.repo.MaxConcurrent = 1
	if err := e.st.UpdateRepository(context.Background(), e.repo); err != nil {
		t.Fatal(err)
	}
	first := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=slow"})
	second := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=ok"})
	claim(t, e, first)
	if ok, err := e.mgr.TryClaim(context.Background(), second); ok || err != nil {
		t.Fatalf("a second task of a repository limited to 1 must wait: %v %v", ok, err)
	}
	if got, _ := e.st.GetTask(context.Background(), second.ID); got.State != task.Pending {
		t.Fatalf("waiting task must stay PENDING: %s", got.State)
	}

	// Another repository is not affected by that limit.
	other := e.otherRepo(t)
	third := &task.Task{Title: "Other", Instruction: "FAKE_MODE=ok", RepositoryID: other.ID, Runtime: e.rt.Name(),
		Source: "test", BaseBranch: "main", MaxIterations: 1, TimeoutSec: 30, BudgetUSD: 5}
	if err := e.st.CreateTask(context.Background(), third, store.ActorUser); err != nil {
		t.Fatal(err)
	}
	claim(t, e, third)
	e.waitState(t, third.ID, task.Completed)

	// Once the first finishes, the second can start.
	e.waitState(t, first.ID, task.Completed)
	waitFor(t, func() bool { return e.mgr.Running() == 0 })
	claim(t, e, second)
	e.waitState(t, second.ID, task.Completed)
}

func TestSetMaxWorkers(t *testing.T) {
	e := setup(t, 1)
	woken := make(chan struct{}, 4)
	e.mgr.onFree = func() {
		select {
		case woken <- struct{}{}:
		default:
		}
	}
	a := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=slow"})
	b := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=ok"})
	claim(t, e, a)
	if ok, _ := e.mgr.TryClaim(context.Background(), b); ok {
		t.Fatal("limit 1 must block the second task")
	}
	e.mgr.SetMaxWorkers(2)
	select {
	case <-woken:
	default:
		t.Fatal("raising the limit must wake the scheduler")
	}
	claim(t, e, b)
	e.waitState(t, b.ID, task.Completed)

	// Lowering the limit below the running count does not stop anything.
	e.mgr.SetMaxWorkers(1)
	if got, _ := e.st.GetTask(context.Background(), a.ID); got.State.Terminal() {
		t.Fatalf("running task affected: %s", got.State)
	}
	e.waitState(t, a.ID, task.Completed)
}
