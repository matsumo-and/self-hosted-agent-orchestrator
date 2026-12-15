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

	"github.com/google/uuid"

	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/gitwt"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/runtime"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/store"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/task"
)

// maxPlanLen bounds the stored research plan.
const maxPlanLen = 20000

// researchBudgetShare caps the research phase at this share of the remaining
// budget so implementation is not starved. The CLI only checks the budget
// after a turn, so this is a target rather than a hard limit.
const researchBudgetShare = 0.5

// execute runs one attempt of a claimed task (RESEARCHING or IMPLEMENTING)
// through the pipeline and records the final state.
func (m *Manager) execute(ctx context.Context, t *task.Task) {
	log := m.log.With("task_id", t.ID, "attempt", t.Attempt)
	log.Info("task started", "state", t.State)
	// DB writes after cancellation must still succeed, so use a detached context.
	dbctx := context.WithoutCancel(ctx)
	m.finish(dbctx, t.ID, m.pipeline(ctx, dbctx, t, log), log)
}

func (m *Manager) finish(dbctx context.Context, id string, outcome store.Transition, log *slog.Logger) {
	if outcome.To == "" { // detached: the task stays as it is for the next start to adopt
		log.Info("worker detached", "state", outcome.From)
		return
	}
	// Agent output can echo secrets; redact everything that is stored or served.
	outcome.Message = Redact(outcome.Message)
	outcome.ErrorMessage = Redact(outcome.ErrorMessage)
	if _, err := m.store.TransitionTask(dbctx, id, outcome); err != nil {
		log.Error("record task outcome", "err", err, "to", outcome.To)
		return
	}
	log.Info("task finished", "state", outcome.To, "error_code", outcome.ErrorCode)
}

// workspace is everything the phases of one attempt share.
type workspace struct {
	rt   runtime.Runtime
	repo *task.Repository
	wt   *gitwt.Worktree
	// feedback is the failing verify output the next implementation run must fix.
	feedback string
}

func failFrom(from task.State, code task.ErrorCode, msg string) store.Transition {
	return store.Transition{From: from, To: task.Failed, Actor: store.ActorSystem, ErrorCode: code, ErrorMessage: msg}
}

// pipeline prepares the worktree, then runs RESEARCHING (if the task asks for
// it), IMPLEMENTING and the VERIFYING feedback loop. It returns the final
// transition to record.
func (m *Manager) pipeline(ctx, dbctx context.Context, t *task.Task, log *slog.Logger) store.Transition {
	ws, stop := m.prepare(ctx, dbctx, t, log)
	if stop != nil {
		return *stop
	}
	res, stop := m.runPhase(ctx, dbctx, t, ws, log)
	if stop != nil {
		return *stop
	}
	return m.advance(ctx, dbctx, t, ws, res, log)
}

// advance continues the pipeline after the phase t.State finished
// successfully with res, and returns the final transition.
func (m *Manager) advance(ctx, dbctx context.Context, t *task.Task, ws *workspace, res runtime.Result, log *slog.Logger) store.Transition {
	if t.State == task.Researching {
		// Plan mode is the CLI's own guarantee; verify it rather than trust it.
		if changes, err := gitwt.Changes(dbctx, ws.wt.Path); err != nil {
			return failFrom(task.Researching, task.ErrGit, "check worktree after research: "+err.Error())
		} else if len(changes) > 0 {
			return failFrom(task.Researching, task.ErrAgent, fmt.Sprintf("research phase modified the worktree (%d paths, first: %s)", len(changes), changes[0]))
		}
		// A cancel or timeout that raced with a successful research still stops the pipeline.
		if c := m.stopOutcome(ctx, task.Researching); c != nil {
			return *c
		}
		plan := truncate(Redact(res.Summary), maxPlanLen)
		if err := m.store.SetTaskPlan(dbctx, t.ID, plan); err != nil {
			log.Error("store plan", "err", err)
		}
		next, err := m.store.TransitionTask(dbctx, t.ID, store.Transition{From: task.Researching, To: task.Implementing,
			Actor: store.ActorSystem, Message: "research completed"})
		if err != nil {
			return failFrom(task.Researching, task.ErrInternal, "start implementation: "+err.Error())
		}
		t = next
		var stop *store.Transition
		res, stop = m.runPhase(ctx, dbctx, t, ws, log)
		if stop != nil {
			return *stop
		}
	}
	return m.verifyLoop(ctx, dbctx, t, ws, res.Summary, log)
}

// verifyLoop runs the repository's verify command after a successful
// implementation (t in IMPLEMENTING) or, after a restart, again from
// VERIFYING. A failure is fed back to the agent in the same session until it
// passes or max_iterations feedback rounds are used up.
func (m *Manager) verifyLoop(ctx, dbctx context.Context, t *task.Task, ws *workspace, summary string, log *slog.Logger) store.Transition {
	command := strings.TrimSpace(ws.repo.VerifyCommand)
	if t.State == task.Implementing && command == "" {
		return m.deliver(ctx, dbctx, t, ws, summary, log)
	}
	for {
		if t.State == task.Implementing {
			next, err := m.store.TransitionTask(dbctx, t.ID, store.Transition{From: task.Implementing, To: task.Verifying,
				Actor: store.ActorSystem, Message: "running verify command"})
			if err != nil {
				return failFrom(task.Implementing, task.ErrInternal, "start verify: "+err.Error())
			}
			t = next
		}
		if command == "" { // VERIFYING after a restart, but the command was removed meanwhile
			return m.deliver(ctx, dbctx, t, ws, summary, log)
		}
		vr, stop := m.runCommand(ctx, dbctx, t, ws, kindVerify, command, log)
		if stop != nil {
			return *stop
		}
		if vr.passed {
			return m.deliver(ctx, dbctx, t, ws, summary, log)
		}
		if t.Iteration >= t.MaxIterations {
			return failFrom(task.Verifying, task.ErrMaxIterations, truncate(fmt.Sprintf(
				"verify still failing (exit %d) after %d feedback round(s)\n\n%s", vr.exitCode, t.Iteration, lastLines(vr.tail)), 4000))
		}
		// Check the budget before starting a round, so an exhausted task fails
		// from VERIFYING with the output that would have been fed back.
		if cur, err := m.store.GetTask(dbctx, t.ID); err == nil && cur.BudgetUSD-cur.CostUSD < minBudgetUSD {
			return failFrom(task.Verifying, task.ErrBudgetExceeded, truncate(fmt.Sprintf(
				"verify failed (exit %d) and the budget is exhausted ($%.2f spent of $%.2f)\n\n%s", vr.exitCode, cur.CostUSD, cur.BudgetUSD, lastLines(vr.tail)), 4000))
		}
		next, err := m.store.TransitionTask(dbctx, t.ID, store.Transition{From: task.Verifying, To: task.Implementing,
			Actor: store.ActorSystem, Message: fmt.Sprintf("verify failed (exit %d); feedback round %d of %d", vr.exitCode, t.Iteration+1, t.MaxIterations)})
		if err != nil {
			return failFrom(task.Verifying, task.ErrInternal, "start feedback round: "+err.Error())
		}
		t = next
		ws.feedback = vr.tail
		res, stop := m.runPhase(ctx, dbctx, t, ws, log)
		ws.feedback = ""
		if stop != nil {
			return *stop
		}
		summary = res.Summary
	}
}

// errorTailLines is how much command output goes into an error message.
const errorTailLines = 20

// lastLines returns the last errorTailLines lines of s.
func lastLines(s string) string {
	lines := strings.Split(s, "\n")
	if len(lines) > errorTailLines {
		lines = lines[len(lines)-errorTailLines:]
	}
	return strings.Join(lines, "\n")
}

// prepare resolves the runtime and repository, creates the attempt's worktree
// and runs the repository's setup command in it.
func (m *Manager) prepare(ctx, dbctx context.Context, t *task.Task, log *slog.Logger) (*workspace, *store.Transition) {
	fail := func(code task.ErrorCode, msg string) (*workspace, *store.Transition) {
		tr := failFrom(t.State, code, msg)
		return nil, &tr
	}
	rt, ok := m.runtimes[t.Runtime]
	if !ok {
		return fail(task.ErrInternal, "unknown runtime "+t.Runtime)
	}
	repo, err := m.store.GetRepository(dbctx, t.RepositoryID)
	if err != nil {
		return fail(task.ErrInternal, "load repository: "+err.Error())
	}
	// Check the budget before creating a worktree so an exhausted task leaves nothing behind.
	if t.BudgetUSD-t.CostUSD < minBudgetUSD {
		return fail(task.ErrBudgetExceeded, fmt.Sprintf("budget exhausted ($%.2f spent of $%.2f)", t.CostUSD, t.BudgetUSD))
	}

	branch := fmt.Sprintf("agent/%s-%d", strings.ToLower(t.ID), t.Attempt)
	if slug := gitwt.Slug(t.Title, 24); slug != "" {
		branch += "-" + slug
	}
	wt, err := m.wt.Create(ctx, repo.LocalPath, fmt.Sprintf("%s-%d", t.ID, t.Attempt), branch, t.BaseBranch)
	if err != nil {
		if c := m.stopOutcome(ctx, t.State); c != nil {
			return nil, c
		}
		return fail(task.ErrGit, err.Error())
	}
	// One agent session per attempt: implementation resumes the research session.
	t.AgentSessionID = uuid.NewString()
	if err := m.store.SetTaskWorkspace(dbctx, t.ID, store.TaskWorkspace{Branch: wt.Branch, WorktreePath: wt.Path, AgentSessionID: t.AgentSessionID}); err != nil {
		return fail(task.ErrInternal, err.Error())
	}
	ws := &workspace{rt: rt, repo: repo, wt: wt}
	if setup := strings.TrimSpace(repo.SetupCommand); setup != "" {
		sr, stop := m.runCommand(ctx, dbctx, t, ws, kindSetup, setup, log)
		if stop != nil {
			return nil, stop
		}
		if !sr.passed {
			return fail(task.ErrSetup, truncate(fmt.Sprintf("setup command failed (exit %d)\n\n%s", sr.exitCode, lastLines(sr.tail)), 4000))
		}
	}
	return ws, nil
}

// runPhase runs one agent execution for the task's current state. A non-nil
// transition means the pipeline must stop with that outcome.
func (m *Manager) runPhase(ctx, dbctx context.Context, t *task.Task, ws *workspace, log *slog.Logger) (runtime.Result, *store.Transition) {
	phase := t.State
	fail := func(code task.ErrorCode, msg string) (runtime.Result, *store.Transition) {
		tr := failFrom(phase, code, msg)
		return runtime.Result{}, &tr
	}
	// Re-read the cost: an earlier phase of this attempt has spent part of the budget.
	cur, err := m.store.GetTask(dbctx, t.ID)
	if err != nil {
		return fail(task.ErrInternal, err.Error())
	}
	remaining := cur.BudgetUSD - cur.CostUSD
	if remaining < minBudgetUSD {
		return fail(task.ErrBudgetExceeded, fmt.Sprintf("budget exhausted ($%.2f spent of $%.2f)", cur.CostUSD, cur.BudgetUSD))
	}

	spec := runtime.RunSpec{WorkDir: ws.wt.Path, SessionID: t.AgentSessionID, MaxBudgetUSD: remaining}
	if phase == task.Researching {
		spec.MaxBudgetUSD = remaining * researchBudgetShare
	}
	switch {
	case phase == task.Researching:
		spec.Mode, spec.Prompt = runtime.ModeReadOnly, BuildResearchPrompt(t, ws.repo, ws.wt)
	case t.Iteration > 0:
		// Feedback round: the session already holds the task and earlier work.
		spec.Mode, spec.Resume, spec.Prompt = runtime.ModeEdit, true, BuildFeedbackPrompt(ws.repo, t.Iteration, t.MaxIterations, ws.feedback)
	case t.Research:
		spec.Mode, spec.Resume, spec.Prompt = runtime.ModeEdit, true, BuildImplementAfterResearchPrompt(ws.repo)
	default:
		spec.Mode, spec.Prompt = runtime.ModeEdit, BuildPrompt(t, ws.repo, ws.wt)
	}

	execID := store.NewID()
	logDir := filepath.Join(m.logsDir, t.ID)
	if err := os.MkdirAll(logDir, 0o750); err != nil {
		return fail(task.ErrInternal, err.Error())
	}
	spec.StdoutPath = filepath.Join(logDir, execID+".ndjson")
	spec.StderrPath = filepath.Join(logDir, execID+".stderr.log")
	exec := &store.Execution{ID: execID, TaskID: t.ID, Attempt: t.Attempt, Iteration: t.Iteration, Phase: string(phase),
		Kind: "agent", Command: ws.rt.CommandLine(spec), LogPath: spec.StdoutPath, AgentSessionID: t.AgentSessionID}
	if err := m.store.CreateExecution(dbctx, exec); err != nil {
		return fail(task.ErrInternal, err.Error())
	}

	if c := m.stopOutcome(ctx, phase); c != nil { // cancelled while preparing
		_ = m.store.FinishExecution(dbctx, execID, store.ExecutionResult{Status: store.ExecKilled, ErrorMessage: "not started"})
		return runtime.Result{}, c
	}
	h, err := ws.rt.Start(ctx, spec)
	if err != nil {
		_ = m.store.FinishExecution(dbctx, execID, store.ExecutionResult{Status: store.ExecFailed, ErrorMessage: Redact(err.Error())})
		return fail(task.ErrAgent, err.Error())
	}
	if err := m.store.SetExecutionProcess(dbctx, execID, h.PID(), h.PGID(), h.ProcStartedAt()); err != nil {
		log.Error("record process", "err", err)
	}
	log.Info("agent started", "phase", phase, "pid", h.PID(), "execution_id", execID)
	return m.supervise(ctx, dbctx, t.ID, phase, execID, h, log)
}

// supervise follows a running agent until it exits (stopping it when ctx
// ends), records the execution and maps the result to a pipeline decision.
func (m *Manager) supervise(ctx, dbctx context.Context, taskID string, phase task.State, execID string, h runtime.Handle, log *slog.Logger) (runtime.Result, *store.Transition) {
	stopped := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			if !errors.Is(context.Cause(ctx), errDetach) {
				h.Stop(m.grace) // no-op if the process already exited
			}
		case <-stopped:
		}
	}()
	if abandoned := m.pumpLogs(ctx, dbctx, taskID, execID, h.Events(), log); abandoned {
		// Detaching: the agent keeps running and its execution stays "running";
		// logs persisted so far carry their file offsets, so adoption resumes there.
		close(stopped)
		return runtime.Result{}, m.stopOutcome(ctx, phase)
	}
	res, waitErr := h.Wait()
	close(stopped)

	er := store.ExecutionResult{ExitCode: &res.ExitCode, AgentSessionID: res.SessionID, ErrorMessage: Redact(res.ErrorMessage)}
	if res.CostUSD > 0 {
		er.CostUSD = &res.CostUSD // FinishExecution adds it to the task
	}
	finishExec := func(status string) {
		er.Status = status
		if err := m.store.FinishExecution(dbctx, execID, er); err != nil {
			log.Error("record execution", "err", err, "execution_id", execID)
		}
	}
	if waitErr != nil && er.ErrorMessage == "" {
		er.ErrorMessage = Redact(waitErr.Error())
	}

	// A successful result wins even if a cancel/timeout arrived after the agent
	// had already finished its work.
	if c := m.stopOutcome(ctx, phase); c != nil && !res.Success {
		finishExec(store.ExecKilled)
		return res, c
	}
	if res.Success {
		finishExec(store.ExecSucceeded)
		return res, nil
	}
	finishExec(store.ExecFailed)
	code := task.ErrAgent
	if res.BudgetHit {
		code = task.ErrBudgetExceeded
	}
	tr := failFrom(phase, code, er.ErrorMessage)
	return res, &tr
}

// stopOutcome maps a finished worker context to the task's final transition.
func (m *Manager) stopOutcome(ctx context.Context, from task.State) *store.Transition {
	if ctx.Err() == nil {
		return nil
	}
	tr := store.Transition{From: from, Actor: store.ActorSystem}
	switch cause := context.Cause(ctx); {
	case errors.Is(cause, errCancelled):
		tr.To, tr.Message = task.Cancelled, "cancelled by user"
	case errors.Is(cause, errTimeout):
		tr.To, tr.ErrorCode, tr.ErrorMessage = task.Failed, task.ErrTimeout, "task exceeded its time limit"
	case errors.Is(cause, errDetach):
		return &tr // To == "": leave the task for the next start
	case errors.Is(cause, errShutdown):
		tr.To, tr.ErrorCode, tr.ErrorMessage = task.Failed, task.ErrOrchestratorRestart, "orchestrator shut down while the task was running"
	default:
		tr.To, tr.ErrorCode, tr.ErrorMessage = task.Failed, task.ErrInternal, cause.Error()
	}
	return &tr
}

// pumpLogs persists events in small batches until the stream closes. When
// wctx ends because the orchestrator detaches, it flushes and returns early
// (abandoned = true) without waiting for the process; any other end of wctx
// keeps draining, since the process is being stopped.
func (m *Manager) pumpLogs(wctx, ctx context.Context, taskID, execID string, evs <-chan runtime.Event, log *slog.Logger) (abandoned bool) {
	stop := wctx.Done()
	const maxBatch = 50
	batch := make([]store.NewLogEntry, 0, maxBatch)
	flush := func() {
		if err := m.store.AppendLogs(ctx, taskID, execID, batch); err != nil {
			log.Error("append logs", "err", err)
		}
		batch = batch[:0]
	}
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case e, ok := <-evs:
			if !ok {
				flush()
				return false
			}
			batch = append(batch, store.NewLogEntry{TS: e.TS, Stream: e.Stream, Kind: e.Kind, Content: Redact(e.Content), Offset: e.Offset})
			if len(batch) >= maxBatch {
				flush()
			}
		case <-tick.C:
			if len(batch) > 0 {
				flush()
			}
		case <-stop:
			if errors.Is(context.Cause(wctx), errDetach) {
				flush()
				return true
			}
			stop = nil
		}
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "…"
}
