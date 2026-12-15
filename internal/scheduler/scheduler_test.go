package scheduler

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/store"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/task"
)

// fakeClaimer refuses tasks of blocked repositories, like a repository at its
// own concurrency limit.
type fakeClaimer struct {
	max     int
	blocked map[string]bool
	claimed []string
}

func (f *fakeClaimer) TryClaim(_ context.Context, t *task.Task) (bool, error) {
	if len(f.claimed) >= f.max || f.blocked[t.RepositoryID] {
		return false, nil
	}
	f.claimed = append(f.claimed, t.Title)
	return true, nil
}
func (f *fakeClaimer) Running() int    { return len(f.claimed) }
func (f *fakeClaimer) MaxWorkers() int { return f.max }

func TestPassSkipsRepositoriesAtTheirLimit(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	busy := &task.Repository{Name: "busy", LocalPath: "/busy", DefaultBranch: "main"}
	idle := &task.Repository{Name: "idle", LocalPath: "/idle", DefaultBranch: "main"}
	for _, r := range []*task.Repository{busy, idle} {
		if err := st.CreateRepository(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	// Higher-priority tasks of the busy repository come first in the queue.
	add := func(title string, repo *task.Repository, prio int) {
		tk := &task.Task{Title: title, Instruction: "x", RepositoryID: repo.ID, Runtime: "r", Source: "test",
			BaseBranch: "main", MaxIterations: 1, TimeoutSec: 60, BudgetUSD: 1, Priority: prio}
		if err := st.CreateTask(ctx, tk, store.ActorUser); err != nil {
			t.Fatal(err)
		}
	}
	// More blocked tasks than one page holds.
	for i := range pageSize + 5 {
		add(fmt.Sprintf("busy-%d", i), busy, 10)
	}
	add("idle-1", idle, 0)
	add("idle-2", idle, 0)

	c := &fakeClaimer{max: 1, blocked: map[string]bool{busy.ID: true}}
	s := New(st, c, time.Hour, slog.New(slog.NewTextHandler(io.Discard, nil)))
	s.pass(ctx)
	if len(c.claimed) != 1 || c.claimed[0] != "idle-1" {
		t.Fatalf("claimed %v; tasks behind a blocked repository must still start", c.claimed)
	}
}
