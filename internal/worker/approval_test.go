package worker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/store"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/task"
)

func (e *env) requireApproval(t *testing.T) string {
	t.Helper()
	origin := e.withRemote(t)
	e.repo.RequireApproval = true
	if err := e.st.UpdateRepository(context.Background(), e.repo); err != nil {
		t.Fatal(err)
	}
	return origin
}

func remoteHasBranch(t *testing.T, origin, branch string) bool {
	t.Helper()
	_, err := os.Stat(filepath.Join(origin, "refs", "heads", branch))
	return err == nil
}

func TestApprovalHoldsDeliveryUntilApproved(t *testing.T) {
	e := setup(t, 1)
	origin := e.requireApproval(t)
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=ok"})
	claim(t, e, tk)
	held := e.waitState(t, tk.ID, task.WaitingApproval)
	if held.CommitSHA == "" || !strings.Contains(lastMessage(t, e, tk.ID), "Waiting for approval") {
		t.Fatalf("task %+v, message %q", held, lastMessage(t, e, tk.ID))
	}
	if remoteHasBranch(t, origin, held.Branch) {
		t.Fatal("nothing may be pushed before approval")
	}
	if _, err := os.Stat(held.WorktreePath); err != nil {
		t.Fatal("the worktree must be kept for review")
	}
	waitFor(t, func() bool { return e.mgr.Running() == 0 }) // waiting does not hold a worker slot

	// The decision survives a restart of the orchestrator.
	_ = e.mgr.Shutdown(context.Background())
	e.restartManager(t)
	recoverNow(t, e)
	if got, _ := e.st.GetTask(context.Background(), tk.ID); got.State != task.WaitingApproval {
		t.Fatalf("after restart: %s", got.State)
	}

	if _, err := e.mgr.Decide(context.Background(), tk.ID, true, held.CommitSHA, "looks good", store.ActorUser); err != nil {
		t.Fatal(err)
	}
	got := e.waitState(t, tk.ID, task.Completed)
	if got.PRURL != "https://github.com/o/r/pull/1" || !remoteHasBranch(t, origin, got.Branch) {
		t.Fatalf("not delivered: %+v", got)
	}
	approvals, _ := e.st.ListApprovals(context.Background(), tk.ID)
	if len(approvals) != 1 || approvals[0].Decision != store.DecisionApproved || approvals[0].CommitSHA != held.CommitSHA ||
		approvals[0].Comment != "looks good" || approvals[0].Actor != store.ActorUser {
		t.Fatalf("approvals %+v", approvals[0])
	}
}

func TestApprovalRejected(t *testing.T) {
	e := setup(t, 1)
	origin := e.requireApproval(t)
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=ok"})
	claim(t, e, tk)
	held := e.waitState(t, tk.ID, task.WaitingApproval)
	if _, err := e.mgr.Decide(context.Background(), tk.ID, false, "", "wrong approach", store.ActorUser); err != nil {
		t.Fatal(err)
	}
	got := e.waitState(t, tk.ID, task.Failed)
	if got.ErrorCode != task.ErrRejected || !strings.Contains(got.ErrorMessage, "wrong approach") {
		t.Fatalf("task %+v", got)
	}
	if remoteHasBranch(t, origin, held.Branch) {
		t.Fatal("a rejected task must not be pushed")
	}
	if _, err := os.Stat(held.WorktreePath); err != nil {
		t.Fatal("the worktree is kept after rejection (cleanup is explicit)")
	}
	// A decision is only possible while waiting.
	var inv *task.ErrInvalidTransition
	if _, err := e.mgr.Decide(context.Background(), tk.ID, true, held.CommitSHA, "", store.ActorUser); !errors.As(err, &inv) {
		t.Fatalf("decide on FAILED: %v", err)
	}
}

// An approval covers one commit: if the worktree changed after it was
// approved, the new commit has to be approved again.
func TestApprovalCoversOnlyTheApprovedCommit(t *testing.T) {
	e := setup(t, 1)
	origin := e.requireApproval(t)
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=ok"})
	claim(t, e, tk)
	held := e.waitState(t, tk.ID, task.WaitingApproval)
	if err := os.WriteFile(filepath.Join(held.WorktreePath, "late.txt"), []byte("edited while waiting\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := e.mgr.Decide(context.Background(), tk.ID, true, held.CommitSHA, "", store.ActorUser); err != nil {
		t.Fatal(err)
	}
	again := e.waitState(t, tk.ID, task.WaitingApproval)
	if again.CommitSHA == held.CommitSHA || !strings.Contains(lastMessage(t, e, tk.ID), "changed after") {
		t.Fatalf("commit %s -> %s, message %q", held.CommitSHA, again.CommitSHA, lastMessage(t, e, tk.ID))
	}
	if remoteHasBranch(t, origin, held.Branch) {
		t.Fatal("an unapproved commit was pushed")
	}
	if _, err := e.mgr.Decide(context.Background(), tk.ID, true, again.CommitSHA, "", store.ActorUser); err != nil {
		t.Fatal(err)
	}
	got := e.waitState(t, tk.ID, task.Completed)
	if head := gitRun(t, "", "--git-dir", origin, "rev-parse", "refs/heads/"+got.Branch); head != again.CommitSHA {
		t.Fatalf("pushed %s, approved %s", head, again.CommitSHA)
	}
}

func TestApprovalNeedsTheReviewedCommit(t *testing.T) {
	e := setup(t, 1)
	e.requireApproval(t)
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=ok"})
	claim(t, e, tk)
	e.waitState(t, tk.ID, task.WaitingApproval)
	for _, sha := range []string{"", "0123456789abcdef0123456789abcdef01234567"} {
		if _, err := e.mgr.Decide(context.Background(), tk.ID, true, sha, "", store.ActorUser); !errors.Is(err, task.ErrStaleReview) {
			t.Fatalf("approve %q: %v", sha, err)
		}
	}
	if got, _ := e.st.GetTask(context.Background(), tk.ID); got.State != task.WaitingApproval {
		t.Fatalf("state %s", got.State)
	}
}

// After an approval given long after the task's own timeout, a restart during
// delivery must not fail it with a timeout.
func TestApprovedDeliveryResumesAfterTaskTimeout(t *testing.T) {
	e := setup(t, 1)
	e.requireApproval(t)
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=ok", TimeoutSec: 3})
	claim(t, e, tk)
	held := e.waitState(t, tk.ID, task.WaitingApproval)
	time.Sleep(3500 * time.Millisecond) // the task's own timeout has passed
	// As if Decide recorded the approval and the orchestrator died before delivering.
	if _, err := e.st.TransitionTask(context.Background(), tk.ID, store.Transition{From: task.WaitingApproval, To: task.CreatingPR,
		Actor: store.ActorUser, Decision: &store.Decision{Kind: store.DecisionApproved}}); err != nil {
		t.Fatal(err)
	}
	_ = e.mgr.Shutdown(context.Background())
	e.restartManager(t)
	recoverNow(t, e)
	got := e.waitState(t, tk.ID, task.Completed)
	if got.PRURL == "" || got.CommitSHA != held.CommitSHA {
		t.Fatalf("task %+v", got)
	}
}
