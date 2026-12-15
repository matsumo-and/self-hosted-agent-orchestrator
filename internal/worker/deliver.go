package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/github"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/gitwt"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/procutil"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/store"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/task"
)

// Execution kinds for the delivery stage.
const (
	kindGit = "git"
	kindGH  = "gh"
)

// remoteEnvAllow is the environment for git push and gh: the command
// allowlist plus what credential helpers, ssh and gh need. ORCH_* settings
// are never passed.
var remoteEnvAllow = append(append([]string{"SSH_AUTH_SOCK", "GIT_SSH_COMMAND", "GIT_SSH"}, cmdEnvAllow...), github.EnvAllow...)

// gitSafety disables hooks and signing for the orchestrator's own git
// commands: they must be predictable and never wait for a prompt. Checks
// belong in the verify command.
var gitSafety = []string{"-c", "core.hooksPath=/dev/null", "-c", "commit.gpgsign=false", "-c", "core.fsmonitor=false"}

// fallbackIdentity is used when the repository has no committer configured.
var fallbackIdentity = []string{"-c", "user.name=Agent Orchestrator", "-c", "user.email=agent-orchestrator@localhost"}

// deliver runs the CREATING_PR stage after a successful implementation (and
// verify): commit the worktree, then, if the repository allows it, push the
// branch and open a draft pull request, and remove the worktree. Every step
// is idempotent so a restart can run the stage again. summary is the agent's
// last summary ("" when unknown).
func (m *Manager) deliver(ctx, dbctx context.Context, t *task.Task, ws *workspace, summary string, log *slog.Logger) store.Transition {
	if t.State != task.CreatingPR {
		from := t.State
		next, err := m.store.TransitionTask(dbctx, t.ID, store.Transition{From: from, To: task.CreatingPR,
			Actor: store.ActorSystem, Message: "delivering changes"})
		if err != nil {
			return failFrom(from, task.ErrInternal, "start delivery: "+err.Error())
		}
		t = next
	}
	const phase = task.CreatingPR
	fail := func(code task.ErrorCode, msg string) store.Transition {
		return failFrom(phase, code, truncate(msg, 4000))
	}
	done := func(msg string) store.Transition {
		return store.Transition{From: phase, To: task.Completed, Actor: store.ActorSystem, Message: truncate(msg, 2000)}
	}
	dir := ws.wt.Path
	// The worktree's .git file is writable by the agent: make sure git will use
	// the registered repository's git directory (and so its config) before
	// running anything there with the user's credentials.
	if err := gitwt.VerifyWorktree(dbctx, ws.repo.LocalPath, dir); err != nil {
		return fail(task.ErrGit, err.Error())
	}

	// 1. Commit whatever the agent left uncommitted.
	changes, err := gitwt.Changes(dbctx, dir)
	if err != nil {
		return fail(task.ErrGit, "check worktree: "+err.Error())
	}
	if len(changes) > 0 {
		env := procutil.FilterEnv(os.Environ(), cmdEnvAllow)
		res, stop := m.runProc(ctx, dbctx, t, procSpec{kind: kindGit, display: "git add -A", path: "git",
			args: append(append([]string{}, gitSafety...), "add", "-A"), dir: dir, env: env}, log)
		if stop != nil {
			return *stop
		}
		if !res.passed {
			return fail(task.ErrGit, "git add failed\n\n"+lastLines(res.tail))
		}
		args := append([]string{}, gitSafety...)
		if gitwt.ConfigValue(dbctx, dir, "user.email") == "" {
			args = append(args, fallbackIdentity...)
		}
		subject, body := commitMessage(t)
		args = append(args, "commit", "--no-verify", "--quiet", "-m", subject, "-m", body)
		res, stop = m.runProc(ctx, dbctx, t, procSpec{kind: kindGit, display: "git commit -m " + subject, path: "git",
			args: args, dir: dir, env: env}, log)
		if stop != nil {
			return *stop
		}
		if !res.passed {
			return fail(task.ErrGit, "git commit failed\n\n"+lastLines(res.tail))
		}
	}

	// 2. Anything to deliver at all?
	ahead, err := gitwt.Ahead(dbctx, dir, t.BaseBranch)
	if err != nil {
		return fail(task.ErrGit, "compare with base: "+err.Error())
	}
	if ahead == 0 {
		return done(joinNonEmpty("No changes to deliver.", summary))
	}
	sha, err := gitwt.Head(dbctx, dir)
	if err != nil {
		return fail(task.ErrGit, "read HEAD: "+err.Error())
	}
	if err := m.store.SetTaskCommit(dbctx, t.ID, sha); err != nil {
		log.Error("store commit", "err", err)
	}
	// Hold the work for a person when the repository asks for it. An approval
	// covers exactly the commit it was given for; anything else waits again.
	if ws.repo.RequireApproval {
		approved, err := m.store.ApprovedCommit(dbctx, t.ID, t.Attempt)
		if err != nil {
			return fail(task.ErrInternal, "read approval: "+err.Error())
		}
		if approved != sha {
			if c := m.stopOutcome(ctx, phase); c != nil {
				return *c
			}
			msg := fmt.Sprintf("Waiting for approval of %s on branch %s.", short(sha), t.Branch)
			if approved != "" {
				msg += fmt.Sprintf(" The branch changed after %s was approved.", short(approved))
			}
			return store.Transition{From: phase, To: task.WaitingApproval, Actor: store.ActorSystem, Message: truncate(joinNonEmpty(msg, summary), 2000)}
		}
	}
	if !ws.repo.CreatePR {
		return done(joinNonEmpty(fmt.Sprintf("Committed %s on branch %s (pull requests are disabled for this repository).", short(sha), t.Branch), summary))
	}
	if c := m.stopOutcome(ctx, phase); c != nil {
		return *c
	}

	// 3. Push the branch. Never forced: a rejected push fails the task. The
	// effective push URL (after any insteadOf rewrite) must still be the
	// remote registered with the repository.
	if url, err := gitwt.PushURL(dbctx, dir); err != nil || url != ws.repo.RemoteURL {
		return fail(task.ErrGit, fmt.Sprintf("origin push URL %q does not match the registered remote %q; register the repository again if it moved", url, ws.repo.RemoteURL))
	}
	pushEnv := gitwt.Env(procutil.FilterEnv(os.Environ(), remoteEnvAllow))
	res, stop := m.runProc(ctx, dbctx, t, procSpec{kind: kindGit, display: "git push origin HEAD:refs/heads/" + t.Branch, path: "git",
		args: append(append([]string{}, gitSafety...), "push", "--no-verify", "--porcelain", "origin", "HEAD:refs/heads/"+t.Branch),
		dir:  dir, env: pushEnv}, log)
	if stop != nil {
		return *stop
	}
	if !res.passed {
		return fail(task.ErrGit, "git push failed\n\n"+lastLines(res.tail))
	}

	// 4. Reuse an open PR for the branch, or open a draft.
	gh := github.CLI{Path: m.ghBin, Env: GHEnv()}
	ghRepo := github.RepoFromRemote(ws.repo.RemoteURL) // "" only for non-hosted remotes (e.g. a local path)
	url, err := gh.FindOpenPR(ctx, dir, ghRepo, t.Branch)
	if err != nil {
		if c := m.stopOutcome(ctx, phase); c != nil {
			return *c
		}
		return fail(task.ErrGitHub, Redact(err.Error()))
	}
	if url == "" {
		if c := m.stopOutcome(ctx, phase); c != nil {
			return *c
		}
		bodyPath := filepath.Join(m.logsDir, t.ID, fmt.Sprintf("pr-body-%d.md", t.Attempt))
		if err := os.WriteFile(bodyPath, []byte(prBody(t, ws.repo, summary)), 0o600); err != nil {
			return fail(task.ErrInternal, "write PR body: "+err.Error())
		}
		title := commitTitle(t)
		res, stop := m.runProc(ctx, dbctx, t, procSpec{kind: kindGH, display: "gh pr create --draft --title " + title, path: gh.Bin(),
			args: github.CreateArgs(ghRepo, t.BaseBranch, t.Branch, title, bodyPath), dir: dir, env: gh.Env}, log)
		if stop != nil {
			return *stop
		}
		url = github.ParsePRURL(res.tail)
		if url == "" {
			// gh may have created it and failed afterwards; look once more before giving up.
			if found, err := gh.FindOpenPR(ctx, dir, ghRepo, t.Branch); err == nil && found != "" {
				url = found
			} else {
				return fail(task.ErrGitHub, fmt.Sprintf("gh pr create failed (exit %d)\n\n%s", res.exitCode, lastLines(res.tail)))
			}
		}
	}
	if err := m.store.SetTaskPR(dbctx, t.ID, url); err != nil {
		// Keep the worktree: without the URL a restart could not tell the PR exists.
		return fail(task.ErrInternal, fmt.Sprintf("store PR url %s: %v", url, err))
	}

	// 5. The branch is safe on the remote: remove the worktree unless it is dirty.
	if err := m.wt.Remove(dbctx, ws.repo.LocalPath, dir); err != nil {
		log.Warn("keep worktree", "err", err)
	} else if err := m.store.SetWorktreeRemoved(dbctx, t.ID, t.Attempt); err != nil {
		log.Error("record worktree removal", "err", err)
	}
	return done(joinNonEmpty("Draft PR: "+url, summary))
}

// GHEnv is the environment for gh: never interactive, no update checks.
func GHEnv() []string {
	return append(procutil.FilterEnv(os.Environ(), remoteEnvAllow),
		"GH_PROMPT_DISABLED=1", "GH_NO_UPDATE_NOTIFIER=1", "NO_COLOR=1", "GIT_TERMINAL_PROMPT=0")
}

// commitTitle is the task title as a one-line subject.
func commitTitle(t *task.Task) string {
	s := strings.TrimSpace(firstLine(Redact(t.Title)))
	if s == "" {
		s = "Agent task " + t.ID
	}
	if utf8.RuneCountInString(s) > 72 {
		s = string([]rune(s)[:71]) + "…"
	}
	return s
}

func commitMessage(t *task.Task) (subject, body string) {
	return commitTitle(t), fmt.Sprintf("Orchestrator-Task: %s\nOrchestrator-Attempt: %d\nAgent-Runtime: %s", t.ID, t.Attempt, t.Runtime)
}

// prBody renders the draft PR description. The agent's summary is quoted in a
// code block so it cannot mention people or close issues.
func prBody(t *task.Task, repo *task.Repository, summary string) string {
	var b strings.Builder
	b.WriteString("## Task\n\n")
	b.WriteString(truncate(Redact(t.Instruction), 8000))
	b.WriteString("\n\n## Agent summary\n\n")
	if strings.TrimSpace(summary) == "" {
		b.WriteString("_Not available (the orchestrator restarted after the agent finished)._\n")
	} else {
		b.WriteString("```text\n")
		b.WriteString(strings.ReplaceAll(truncate(Redact(summary), 8000), "```", "`\u200b``"))
		b.WriteString("\n```\n")
	}
	b.WriteString("\n## Verification\n\n")
	if v := strings.TrimSpace(repo.VerifyCommand); v != "" {
		fmt.Fprintf(&b, "`%s` passed", strings.ReplaceAll(v, "`", "'"))
		if t.Iteration > 0 {
			fmt.Fprintf(&b, " after %d feedback round(s)", t.Iteration)
		}
		b.WriteString(".\n")
	} else {
		b.WriteString("No verify command is configured for this repository.\n")
	}
	if _, ref, ok := strings.Cut(t.SourceRef, "/"); ok && t.Source == "github_issue" {
		fmt.Fprintf(&b, "\nRefs %s\n", ref) // OWNER/REPO#N
	}
	fmt.Fprintf(&b, "\n---\n_Opened as a draft by agent-orchestrator for task `%s` (attempt %d). Review before marking it ready; the orchestrator never merges._\n", t.ID, t.Attempt)
	return b.String()
}

func firstLine(s string) string {
	l, _, _ := strings.Cut(s, "\n")
	return l
}

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

func joinNonEmpty(head, tail string) string {
	if strings.TrimSpace(tail) == "" {
		return head
	}
	return head + "\n\n" + tail
}

// CleanupWorktree removes a finished task's worktree. It refuses while the
// task runs or when the worktree has uncommitted changes (gitwt.ErrDirty);
// the branch and its commits stay in the repository.
func (m *Manager) CleanupWorktree(ctx context.Context, id string) (*task.Task, error) {
	// A terminal task only runs again after a retry, which gives it a new
	// worktree (<id>-<attempt>) and resets worktree_path; removal below uses
	// the path read here and SetWorktreeRemoved is guarded by the attempt, so
	// no lock is held during the git commands.
	m.mu.Lock()
	_, busy := m.running[id]
	m.mu.Unlock()
	if busy {
		return nil, task.ErrRunning
	}
	t, err := m.store.GetTask(ctx, id)
	if err != nil {
		return nil, err
	}
	if !t.State.Terminal() {
		return nil, task.ErrNotFinished
	}
	if t.WorktreePath == "" || t.WorktreeRemovedAt != nil {
		return t, nil
	}
	repo, err := m.store.GetRepository(ctx, t.RepositoryID)
	if err != nil {
		return nil, err
	}
	if err := m.wt.Remove(ctx, repo.LocalPath, t.WorktreePath); err != nil {
		return nil, err
	}
	if err := m.store.SetWorktreeRemoved(ctx, t.ID, t.Attempt); err != nil {
		return nil, err
	}
	return m.store.GetTask(ctx, id)
}

// approvedDeliveryTimeout bounds the delivery that follows an approval. The
// task's own timeout counts from its start and may have passed while waiting.
const approvedDeliveryTimeout = 10 * time.Minute

// Decide records a person's decision on a task in WAITING_APPROVAL. Approval
// moves it to CREATING_PR and delivers the approved commit (push, PR,
// cleanup) right away; rejection fails it and keeps the worktree.
//
// reviewedSHA is the commit the person reviewed; an approval for any other
// commit is refused with task.ErrStaleReview.
func (m *Manager) Decide(ctx context.Context, id string, approve bool, reviewedSHA, comment, actor string) (*task.Task, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, err := m.store.GetTask(ctx, id)
	if err != nil {
		return nil, err
	}
	if t.State != task.WaitingApproval {
		to := task.CreatingPR
		if !approve {
			to = task.Failed
		}
		return nil, &task.ErrInvalidTransition{From: t.State, To: to}
	}
	comment = Redact(comment)
	if !approve {
		msg := "rejected"
		if comment != "" {
			msg += ": " + comment
		}
		return m.store.TransitionTask(ctx, id, store.Transition{From: task.WaitingApproval, To: task.Failed, Actor: actor,
			Message: msg, ErrorCode: task.ErrRejected, ErrorMessage: truncate(msg, 4000),
			Decision: &store.Decision{Kind: store.DecisionRejected, Comment: comment}})
	}
	if reviewedSHA == "" || reviewedSHA != t.CommitSHA {
		return nil, task.ErrStaleReview
	}
	if m.closed {
		return nil, errors.New("orchestrator is shutting down")
	}
	ws, err := m.workspaceOf(ctx, t)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", task.ErrNoWorktree, err)
	}
	msg := "approved " + short(t.CommitSHA)
	if comment != "" {
		msg += ": " + comment
	}
	next, err := m.store.TransitionTask(ctx, id, store.Transition{From: task.WaitingApproval, To: task.CreatingPR, Actor: actor,
		Message: truncate(msg, 2000), Decision: &store.Decision{Kind: store.DecisionApproved, Comment: comment}})
	if err != nil {
		return nil, err
	}
	// Delivery runs no agent, so it does not wait for a worker slot.
	m.spawnLocked(next.ID, next.RepositoryID, approvedDeliveryTimeout, func(ctx context.Context) {
		log := m.log.With("task_id", next.ID, "attempt", next.Attempt, "approved", true)
		dbctx := context.WithoutCancel(ctx)
		m.finish(dbctx, next.ID, m.deliver(ctx, dbctx, next, ws, "", log), log)
	})
	return next, nil
}
