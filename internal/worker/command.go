package worker

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/procutil"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/runtime"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/store"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/task"
)

// Execution kinds for repository commands run by the orchestrator itself.
const (
	kindSetup  = "setup"
	kindVerify = "verify"
)

// Limits for the failure output handed back to the agent.
const (
	feedbackMaxLines = 200
	feedbackMaxBytes = 16 << 10
)

// cmdEnvAllow is the environment for setup/verify commands. Toolchains need a
// little more than the agent (caches, module paths), but credentials such as
// GitHub or cloud tokens and the orchestrator's own ORCH_* settings are
// withheld, as they are from the agent.
var cmdEnvAllow = []string{
	"PATH", "HOME", "USER", "LOGNAME", "SHELL", "LANG", "LC_ALL", "LC_CTYPE", "TMPDIR", "TERM",
	"GOPATH", "GOCACHE", "GOMODCACHE", "GOFLAGS", "GOTOOLCHAIN",
	"NODE_OPTIONS", "NPM_CONFIG_CACHE", "PNPM_HOME", "COREPACK_HOME", "JAVA_HOME", "PYENV_ROOT", "RBENV_ROOT",
}

// cmdResult is the outcome of a finished repository command.
type cmdResult struct {
	exitCode int
	passed   bool
	// tail is the end of the combined output, redacted and bounded for a prompt.
	tail string
}

// procSpec describes a process the orchestrator runs itself.
type procSpec struct {
	kind    string // execution kind and log kind
	display string // recorded as the execution's command (redacted)
	path    string
	args    []string
	dir     string
	env     []string
}

// runCommand runs a repository command (setup or verify) with /bin/sh in the
// worktree, streaming its output into the task log. A non-nil transition means
// the task must stop (cancel, timeout, shutdown or an internal error); a
// failing command is reported through cmdResult, not as a stop.
func (m *Manager) runCommand(ctx, dbctx context.Context, t *task.Task, ws *workspace, kind, command string, log *slog.Logger) (cmdResult, *store.Transition) {
	env := append(procutil.FilterEnv(os.Environ(), cmdEnvAllow), "CI=true")
	return m.runProc(ctx, dbctx, t, procSpec{kind: kind, display: command, path: "/bin/sh", args: []string{"-c", command},
		dir: ws.wt.Path, env: env}, log)
}

// runProc runs spec as an execution of t in its current phase, with the
// semantics described at runCommand.
func (m *Manager) runProc(ctx, dbctx context.Context, t *task.Task, spec procSpec, log *slog.Logger) (cmdResult, *store.Transition) {
	phase, kind := t.State, spec.kind
	fail := func(code task.ErrorCode, msg string) (cmdResult, *store.Transition) {
		tr := failFrom(phase, code, msg)
		return cmdResult{}, &tr
	}
	execID := store.NewID()
	logDir := filepath.Join(m.logsDir, t.ID)
	if err := os.MkdirAll(logDir, 0o750); err != nil {
		return fail(task.ErrInternal, err.Error())
	}
	logPath := filepath.Join(logDir, execID+"."+kind+".log")
	exec := &store.Execution{ID: execID, TaskID: t.ID, Attempt: t.Attempt, Iteration: t.Iteration, Phase: string(phase),
		Kind: kind, Command: Redact(spec.display), LogPath: logPath}
	if err := m.store.CreateExecution(dbctx, exec); err != nil {
		return fail(task.ErrInternal, err.Error())
	}
	finish := func(r store.ExecutionResult) {
		if err := m.store.FinishExecution(dbctx, execID, r); err != nil {
			log.Error("record execution", "err", err, "execution_id", execID)
		}
	}
	if c := m.stopOutcome(ctx, phase); c != nil {
		finish(store.ExecutionResult{Status: store.ExecKilled, ErrorMessage: "not started"})
		return cmdResult{}, c
	}

	p, err := procutil.Start(procutil.Spec{Path: spec.path, Args: spec.args, Dir: spec.dir, Env: spec.env,
		StdoutPath: logPath, StderrPath: logPath})
	if err != nil {
		finish(store.ExecutionResult{Status: store.ExecFailed, ErrorMessage: Redact(err.Error())})
		return fail(task.ErrInternal, fmt.Sprintf("start %s command: %v", kind, err))
	}
	if err := m.store.SetExecutionProcess(dbctx, execID, p.PID, p.PGID, p.StartedAt); err != nil {
		log.Error("record process", "err", err)
	}
	log.Info(kind+" started", "pid", p.PID, "execution_id", execID)

	evs := make(chan runtime.Event, 256)
	go followLines(logPath, kind, p.Done(), evs)
	stopped := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			p.Stop(m.grace)
		case <-stopped:
		}
	}()
	// Commands are stopped even when detaching (they are re-run after a
	// restart), so always drain: pass a context that never ends.
	m.pumpLogs(context.Background(), dbctx, t.ID, execID, evs, log) // returns once the output is drained after exit
	code, waitErr := p.Wait()
	close(stopped)
	// The shell has exited, but anything it started in the background is still
	// in its process group. Do not let it run on beside the next agent run.
	// KillGroup only signals while the group is verifiably ours.
	procutil.KillGroup(p.PGID, p.PID, p.StartedAt, m.grace)

	res := cmdResult{exitCode: code, passed: code == 0 && waitErr == nil, tail: outputTail(logPath)}
	er := store.ExecutionResult{ExitCode: &code}
	if c := m.stopOutcome(ctx, phase); c != nil {
		er.Status, er.ErrorMessage = store.ExecKilled, "stopped"
		finish(er)
		return res, c
	}
	if res.passed {
		er.Status = store.ExecSucceeded
	} else {
		er.Status, er.ErrorMessage = store.ExecFailed, fmt.Sprintf("%s command exited with code %d", kind, code)
	}
	finish(er)
	return res, nil
}

// maxLineLen bounds one log line of a command; longer runs without a newline
// (e.g. progress bars redrawn with \r) are split.
const maxLineLen = 16 << 10

// followLines tails a command's output file, emitting one event per line,
// until done is closed and the file is fully read. It closes out.
func followLines(path, kind string, done <-chan struct{}, out chan<- runtime.Event) {
	defer close(out)
	f, err := os.Open(path) //nolint:gosec // G304: path is generated by the orchestrator under its logs dir
	if err != nil {
		out <- runtime.Event{TS: time.Now().UTC(), Stream: "stderr", Kind: "raw", Content: "open log: " + err.Error()}
		return
	}
	defer f.Close()
	var pending []byte
	buf := make([]byte, 32<<10)
	emit := func(line []byte) {
		if s := strings.TrimRight(string(line), "\r"); s != "" {
			out <- runtime.Event{TS: time.Now().UTC(), Stream: "stdout", Kind: kind, Content: s}
		}
	}
	exited := false
	for {
		n, _ := f.Read(buf)
		if n > 0 {
			pending = append(pending, buf[:n]...)
			for {
				i := bytes.IndexByte(pending, '\n')
				if i < 0 {
					break
				}
				emit(pending[:i])
				pending = pending[i+1:]
			}
			for len(pending) >= maxLineLen {
				emit(pending[:maxLineLen])
				pending = pending[maxLineLen:]
			}
			continue
		}
		if exited {
			if len(pending) > 0 {
				emit(pending)
			}
			return
		}
		select {
		case <-done:
			exited = true
		case <-time.After(150 * time.Millisecond):
		}
	}
}

// outputTail returns the last feedbackMaxLines lines (at most feedbackMaxBytes)
// of a command's output, redacted.
func outputTail(path string) string {
	f, err := os.Open(path) //nolint:gosec // G304: path is generated by the orchestrator under its logs dir
	if err != nil {
		return ""
	}
	defer f.Close()
	const window = 4 * feedbackMaxBytes
	if fi, err := f.Stat(); err == nil && fi.Size() > window {
		_, _ = f.Seek(fi.Size()-window, io.SeekStart)
	}
	b, _ := io.ReadAll(f)
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(lines) > feedbackMaxLines {
		lines = lines[len(lines)-feedbackMaxLines:]
	}
	// Redact before trimming so a secret is never cut into an unrecognizable piece.
	s := Redact(strings.ToValidUTF8(strings.Join(lines, "\n"), ""))
	if len(s) > feedbackMaxBytes {
		s = strings.ToValidUTF8(s[len(s)-feedbackMaxBytes:], "")
	}
	return s
}
