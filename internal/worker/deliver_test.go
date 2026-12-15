package worker

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/gitwt"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/store"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/task"
)

func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// withRemote gives the repository a bare origin, enables pull requests and
// points the manager at the fake gh. It returns the origin path.
func (e *env) withRemote(t *testing.T) string {
	t.Helper()
	origin := filepath.Join(t.TempDir(), "origin.git")
	gitRun(t, "", "init", "-q", "--bare", "-b", "main", origin)
	gitRun(t, e.repo.LocalPath, "remote", "add", "origin", origin)
	gitRun(t, e.repo.LocalPath, "push", "-q", "origin", "main")
	e.repo.RemoteURL, e.repo.CreatePR = origin, true
	if err := e.st.UpdateRepository(context.Background(), e.repo); err != nil {
		t.Fatal(err)
	}
	gh, _ := filepath.Abs("../github/testdata/fake-gh.sh")
	e.mgr.ghBin = gh
	return origin
}

func TestDeliverOpensDraftPR(t *testing.T) {
	e := setup(t, 1)
	origin := e.withRemote(t)
	e.setCommands(t, "", "test -f a.txt")
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=ok"})
	claim(t, e, tk)
	got := e.waitState(t, tk.ID, task.Completed)

	if got.PRURL != "https://github.com/o/r/pull/1" || !strings.Contains(lastMessage(t, e, tk.ID), got.PRURL) {
		t.Fatalf("pr %q", got.PRURL)
	}
	if evs := strings.Join(stateEvents(t, e, tk.ID), ","); evs != "PENDING,IMPLEMENTING,VERIFYING,CREATING_PR,COMPLETED" {
		t.Fatalf("transitions %s", evs)
	}
	// The branch was pushed with exactly the delivered commit.
	remoteHead := gitRun(t, "", "--git-dir", origin, "rev-parse", "refs/heads/"+got.Branch)
	if got.CommitSHA == "" || remoteHead != got.CommitSHA {
		t.Fatalf("remote %s, task %s", remoteHead, got.CommitSHA)
	}
	msg := gitRun(t, "", "--git-dir", origin, "log", "-1", "--format=%s%n%b", got.CommitSHA)
	if !strings.HasPrefix(msg, "Fix things") || !strings.Contains(msg, "Orchestrator-Task: "+tk.ID) {
		t.Fatalf("commit message %q", msg)
	}
	files := gitRun(t, "", "--git-dir", origin, "show", "--name-only", "--format=", got.CommitSHA)
	if files != "a.txt" {
		t.Fatalf("committed files %q", files)
	}
	body, err := os.ReadFile(filepath.Join(origin, "fake-prs", strings.ReplaceAll(got.Branch, "/", "_")+".body"))
	if err != nil || !strings.Contains(string(body), "FAKE_MODE=ok") || !strings.Contains(string(body), "`test -f a.txt` passed") ||
		!strings.Contains(string(body), "```text\n") {
		t.Fatalf("pr body %v\n%s", err, body)
	}
	// The worktree was removed; the branch stays in the repository.
	if got.WorktreeRemovedAt == nil {
		t.Fatal("worktree not marked removed")
	}
	if _, err := os.Stat(got.WorktreePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worktree still exists: %v", err)
	}
	gitRun(t, e.repo.LocalPath, "rev-parse", "--verify", "refs/heads/"+got.Branch)
	if s := allExecSummary(t, e, tk.ID); s != "agent:succeeded:0,verify:succeeded:0,git:succeeded:0,git:succeeded:0,git:succeeded:0,gh:succeeded:0" {
		t.Fatalf("executions %s", s)
	}
}

func lastMessage(t *testing.T, e *env, id string) string {
	t.Helper()
	evs, err := e.st.ListTaskEvents(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return evs[len(evs)-1].Message
}

func TestDeliverWithoutPRKeepsLocalCommit(t *testing.T) {
	e := setup(t, 1)
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=ok"})
	claim(t, e, tk)
	got := e.waitState(t, tk.ID, task.Completed)
	if got.PRURL != "" || got.CommitSHA == "" || got.WorktreeRemovedAt != nil {
		t.Fatalf("task %+v", got)
	}
	if head := gitRun(t, e.repo.LocalPath, "rev-parse", "refs/heads/"+got.Branch); head != got.CommitSHA {
		t.Fatalf("branch %s, commit %s", head, got.CommitSHA)
	}
	if changes, _ := gitwt.Changes(context.Background(), got.WorktreePath); len(changes) != 0 {
		t.Fatalf("worktree left dirty: %v", changes)
	}
	if !strings.Contains(lastMessage(t, e, tk.ID), "pull requests are disabled") {
		t.Fatalf("message %q", lastMessage(t, e, tk.ID))
	}
}

func TestDeliverNothingToCommit(t *testing.T) {
	e := setup(t, 1)
	e.withRemote(t)
	// The agent's change is reverted by the verify command: nothing is left to deliver.
	e.setCommands(t, "", "git checkout -q -- . 2>/dev/null; rm -f a.txt")
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=ok"})
	claim(t, e, tk)
	got := e.waitState(t, tk.ID, task.Completed)
	if got.PRURL != "" || got.CommitSHA != "" || !strings.Contains(lastMessage(t, e, tk.ID), "No changes") {
		t.Fatalf("task %+v", got)
	}
}

func TestDeliverReusesOpenPR(t *testing.T) {
	e := setup(t, 1)
	origin := e.withRemote(t)
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=ok"})
	// A PR for the branch is already open (e.g. created just before a restart).
	branch := "agent/" + strings.ToLower(tk.ID) + "-1-fix-things"
	existing := "https://github.com/o/r/pull/42"
	_ = os.MkdirAll(filepath.Join(origin, "fake-prs"), 0o755)
	_ = os.WriteFile(filepath.Join(origin, "fake-prs", strings.ReplaceAll(branch, "/", "_")), []byte(existing+"\n"), 0o600)
	claim(t, e, tk)
	got := e.waitState(t, tk.ID, task.Completed)
	if got.Branch != branch || got.PRURL != existing {
		t.Fatalf("branch %s pr %s", got.Branch, got.PRURL)
	}
	if s := allExecSummary(t, e, tk.ID); strings.Contains(s, "gh:") {
		t.Fatalf("an open PR must be reused, not created again: %s", s)
	}
}

func TestDeliverPushFailure(t *testing.T) {
	e := setup(t, 1)
	origin := e.withRemote(t)
	// Reject every push.
	hook := filepath.Join(origin, "hooks", "pre-receive")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\necho 'denied by policy' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=ok"})
	claim(t, e, tk)
	got := e.waitState(t, tk.ID, task.Failed)
	if got.ErrorCode != task.ErrGit || !strings.Contains(got.ErrorMessage, "denied by policy") || got.CommitSHA == "" {
		t.Fatalf("task %+v", got)
	}
	if got.WorktreeRemovedAt != nil {
		t.Fatal("worktree must be kept when the branch is not on the remote")
	}
}

func TestDeliverGHFailure(t *testing.T) {
	e := setup(t, 1)
	origin := e.withRemote(t)
	_ = os.WriteFile(filepath.Join(origin, "fake-gh-mode"), []byte("fail"), 0o600)
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=ok"})
	claim(t, e, tk)
	got := e.waitState(t, tk.ID, task.Failed)
	if got.ErrorCode != task.ErrGitHub || !strings.Contains(got.ErrorMessage, "Head sha") {
		t.Fatalf("task %+v", got)
	}
}

func TestDeliverGHCreatedThenFailed(t *testing.T) {
	e := setup(t, 1)
	origin := e.withRemote(t)
	_ = os.WriteFile(filepath.Join(origin, "fake-gh-mode"), []byte("createthenfail"), 0o600)
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=ok"})
	claim(t, e, tk)
	got := e.waitState(t, tk.ID, task.Completed)
	if got.PRURL != "https://github.com/o/r/pull/1" {
		t.Fatalf("PR created by a failing gh must be found: %+v", got)
	}
}

func TestRecoverResumesDelivery(t *testing.T) {
	e := setup(t, 1)
	ctx := context.Background()
	e.withRemote(t)
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=ok"})
	// The agent finished and the orchestrator died while delivering.
	ex, h := e.crashedRun(t, tk, task.Implementing)
	_, _ = h.Wait()
	_ = e.st.FinishExecution(ctx, ex.ID, store.ExecutionResult{Status: store.ExecSucceeded})
	if _, err := e.st.TransitionTask(ctx, tk.ID, store.Transition{From: task.Implementing, To: task.CreatingPR}); err != nil {
		t.Fatal(err)
	}
	recoverNow(t, e)
	got := e.waitState(t, tk.ID, task.Completed)
	if got.PRURL == "" || got.CommitSHA == "" {
		t.Fatalf("task %+v", got)
	}
}

func TestCleanupWorktree(t *testing.T) {
	e := setup(t, 1)
	ctx := context.Background()
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=fail"})
	claim(t, e, tk)
	got := e.waitState(t, tk.ID, task.Failed)

	// Dirty: refused, nothing removed.
	if _, err := e.mgr.CleanupWorktree(ctx, tk.ID); !errors.Is(err, gitwt.ErrDirty) {
		t.Fatalf("dirty cleanup: %v", err)
	}
	if err := os.Remove(filepath.Join(got.WorktreePath, "a.txt")); err != nil {
		t.Fatal(err)
	}
	after, err := e.mgr.CleanupWorktree(ctx, tk.ID)
	if err != nil || after.WorktreeRemovedAt == nil {
		t.Fatalf("cleanup: %v %+v", err, after)
	}
	if _, err := os.Stat(got.WorktreePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worktree still exists: %v", err)
	}
	if again, err := e.mgr.CleanupWorktree(ctx, tk.ID); err != nil || again.Version != after.Version {
		t.Fatalf("cleanup must be idempotent: %v", err)
	}

	active := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=hang"})
	claim(t, e, active)
	e.waitState(t, active.ID, task.Implementing)
	if _, err := e.mgr.CleanupWorktree(ctx, active.ID); !errors.Is(err, task.ErrRunning) {
		t.Fatalf("running cleanup: %v", err)
	}
}

func TestDeliverRefusesRedirectedGitDir(t *testing.T) {
	e := setup(t, 1)
	e.withRemote(t)
	// Something in the worktree points its .git file at another repository,
	// whose config would then apply to the orchestrator's git commands.
	e.setCommands(t, "", `git init -q ../evil-$$ && echo "gitdir: $(cd ../evil-$$ && pwd)/.git" > .git`)
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=ok"})
	claim(t, e, tk)
	got := e.waitState(t, tk.ID, task.Failed)
	if got.ErrorCode != task.ErrGit || got.CommitSHA != "" {
		t.Fatalf("task %+v", got)
	}
	if s := allExecSummary(t, e, tk.ID); strings.Contains(s, "git:") {
		t.Fatalf("no git command may run in a redirected worktree: %s", s)
	}
}

func TestDeliverRefusesChangedPushURL(t *testing.T) {
	e := setup(t, 1)
	origin := e.withRemote(t)
	elsewhere := filepath.Join(t.TempDir(), "elsewhere.git")
	gitRun(t, "", "init", "-q", "--bare", elsewhere)
	e.setCommands(t, "", "git config remote.origin.pushurl "+elsewhere)
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=ok"})
	claim(t, e, tk)
	got := e.waitState(t, tk.ID, task.Failed)
	if got.ErrorCode != task.ErrGit || !strings.Contains(got.ErrorMessage, "does not match the registered remote") {
		t.Fatalf("task %+v", got)
	}
	if out := gitRun(t, "", "--git-dir", elsewhere, "for-each-ref"); out != "" {
		t.Fatalf("pushed to the rewritten URL: %s", out)
	}
	_ = origin
}

func TestCancelDuringDelivery(t *testing.T) {
	e := setup(t, 1)
	origin := e.withRemote(t)
	_ = os.WriteFile(filepath.Join(origin, "fake-gh-mode"), []byte("hang"), 0o600)
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=ok"})
	claim(t, e, tk)
	pidFile := filepath.Join(origin, "fake-prs", "hang.pid")
	waitFor(t, func() bool { _, err := os.Stat(pidFile); return err == nil })
	if _, err := e.mgr.Cancel(context.Background(), tk.ID, store.ActorUser); err != nil {
		t.Fatal(err)
	}
	got := e.waitState(t, tk.ID, task.Cancelled)
	if got.PRURL != "" || got.WorktreeRemovedAt != nil {
		t.Fatalf("task %+v", got)
	}
	if s := allExecSummary(t, e, tk.ID); !strings.HasSuffix(s, "gh:killed:0") {
		t.Fatalf("executions %s", s)
	}
}

// deliveryCrash leaves tk in CREATING_PR as if the orchestrator died there.
func deliveryCrash(t *testing.T, e *env, tk *task.Task) {
	t.Helper()
	ctx := context.Background()
	ex, h := e.crashedRun(t, tk, task.Implementing)
	_, _ = h.Wait()
	_ = e.st.FinishExecution(ctx, ex.ID, store.ExecutionResult{Status: store.ExecSucceeded})
	if _, err := e.st.TransitionTask(ctx, tk.ID, store.Transition{From: task.Implementing, To: task.CreatingPR}); err != nil {
		t.Fatal(err)
	}
}

func TestRecoverUnknownDeliveryCommandDoesNotReRun(t *testing.T) {
	e := setup(t, 1)
	origin := e.withRemote(t)
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=ok"})
	deliveryCrash(t, e, tk)
	// A git push was started but its PID never recorded: it may still be running.
	_ = e.st.CreateExecution(context.Background(), &store.Execution{TaskID: tk.ID, Attempt: 1, Phase: string(task.CreatingPR), Kind: kindGit, Command: "git push"})
	recoverNow(t, e)
	got := e.waitState(t, tk.ID, task.Failed)
	if got.ErrorCode != task.ErrOrchestratorRestart {
		t.Fatalf("task %+v", got)
	}
	if out := gitRun(t, "", "--git-dir", origin, "for-each-ref", "refs/heads/agent"); out != "" {
		t.Fatalf("delivery ran again: %s", out)
	}
}

func TestRecoverWithRecordedPRCompletes(t *testing.T) {
	e := setup(t, 1)
	e.withRemote(t)
	tk := e.createTask(t, &task.Task{Instruction: "FAKE_MODE=ok"})
	deliveryCrash(t, e, tk)
	_ = e.st.SetTaskPR(context.Background(), tk.ID, "https://github.com/o/r/pull/7")
	recoverNow(t, e)
	got := e.waitState(t, tk.ID, task.Completed)
	if got.PRURL != "https://github.com/o/r/pull/7" {
		t.Fatalf("task %+v", got)
	}
	if s := allExecSummary(t, e, tk.ID); s != "agent:succeeded:0" {
		t.Fatalf("nothing may run again: %s", s)
	}
}

func TestPRBodyNeutralizesAgentText(t *testing.T) {
	tk := &task.Task{ID: "T1", Attempt: 2, Instruction: "Fix the bug", Iteration: 1}
	repo := &task.Repository{VerifyCommand: "make `test`"}
	body := prBody(tk, repo, "Done. @someone please review\n```\nclosed #12\nghp_"+strings.Repeat("c", 36))
	if strings.Count(body, "```") != 2 || !strings.Contains(body, "```text\nDone. @someone") {
		t.Fatalf("summary must stay inside one code block:\n%s", body)
	}
	if strings.Contains(body, "ghp_") {
		t.Fatal("token not redacted")
	}
	if !strings.Contains(body, "`make 'test'` passed after 1 feedback round(s)") || !strings.Contains(body, "attempt 2") {
		t.Fatalf("body:\n%s", body)
	}
}

func TestPRBodyReferencesTheIssue(t *testing.T) {
	repo := &task.Repository{}
	tk := &task.Task{ID: "t1", Attempt: 1, Source: "github_issue", SourceRef: "github.com/o/r#12"}
	if body := prBody(tk, repo, ""); !strings.Contains(body, "\nRefs o/r#12\n") {
		t.Fatalf("body %q", body)
	}
	tk.Source = "ui"
	if body := prBody(tk, repo, ""); strings.Contains(body, "Refs ") {
		t.Fatalf("body %q", body)
	}
}
