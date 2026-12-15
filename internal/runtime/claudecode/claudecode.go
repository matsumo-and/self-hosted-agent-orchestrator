// Package claudecode runs Claude Code CLI in headless (print) mode.
//
// Invocation: claude -p --output-format stream-json --verbose --session-id|--resume <uuid>
// --permission-mode plan|acceptEdits --settings <json> --max-budget-usd <n> <prompt>
//
// Authentication uses the CLI's existing login on this machine; the orchestrator
// never reads or stores credentials.
package claudecode

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/procutil"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/runtime"
)

// Name is the runtime identifier stored on tasks.
const Name = "claude-code"

// envAllow is the environment passed to the CLI. HOME/USER are needed for its
// keychain-backed login; everything else (tokens, cloud creds) is withheld.
var envAllow = []string{"PATH", "HOME", "USER", "LOGNAME", "SHELL", "LANG", "LC_ALL", "LC_CTYPE", "TMPDIR", "TERM", "CLAUDE_CONFIG_DIR"}

// DefaultDeny is always applied. Pushing, PRs and merging are the orchestrator's
// job; network and credential access are blocked to limit damage from prompt injection.
var DefaultDeny = []string{
	"Bash(git push:*)", "Bash(git remote:*)", "Bash(git config:*)",
	"Bash(gh:*)", "Bash(sudo:*)", "Bash(su:*)",
	"Bash(curl:*)", "Bash(wget:*)", "Bash(ssh:*)", "Bash(scp:*)", "Bash(nc:*)",
	"Bash(security:*)", "Bash(launchctl:*)",
	"WebFetch",
	"Read(~/.ssh/**)", "Read(~/.aws/**)", "Read(~/.config/gh/**)", "Read(~/.gnupg/**)",
	"Read(~/.claude/**)", "Read(~/.netrc)", "Read(**/.env)", "Read(**/.env.*)",
	"Read(**/orchestrator.env)", // the orchestrator's settings, incl. the API token
}

// Runtime implements runtime.Runtime for Claude Code CLI.
type Runtime struct {
	Bin          string
	Model        string   // optional
	AllowedTools []string // extra allow rules, e.g. "Bash(go test:*)"
	Deny         []string // defaults to DefaultDeny
	Env          func() []string
}

// New returns a Runtime using bin (e.g. "claude").
func New(bin, model string, allowedTools []string) *Runtime {
	return &Runtime{Bin: bin, Model: model, AllowedTools: allowedTools, Deny: DefaultDeny, Env: os.Environ}
}

// Name implements runtime.Runtime.
func (r *Runtime) Name() string { return Name }

// Args builds the CLI arguments for spec.
func (r *Runtime) Args(spec runtime.RunSpec) ([]string, error) {
	settings, err := json.Marshal(map[string]any{
		"permissions": map[string]any{"allow": nonNil(r.AllowedTools), "deny": nonNil(r.Deny)},
	})
	if err != nil {
		return nil, err
	}
	mode := "acceptEdits"
	if spec.Mode == runtime.ModeReadOnly {
		mode = "plan"
	}
	// Only the user's own settings are loaded: settings, hooks and MCP servers
	// committed to the target repository (which the agent can also edit) are
	// ignored, so a repo cannot widen the agent's permissions or run hooks.
	args := []string{"-p", "--output-format", "stream-json", "--verbose",
		"--permission-mode", mode, "--settings", string(settings),
		"--setting-sources", "user", "--strict-mcp-config"}
	if spec.Resume {
		args = append(args, "--resume", spec.SessionID)
	} else {
		args = append(args, "--session-id", spec.SessionID)
	}
	if spec.MaxBudgetUSD > 0 {
		args = append(args, "--max-budget-usd", strconv.FormatFloat(spec.MaxBudgetUSD, 'f', 2, 64))
	}
	if r.Model != "" {
		args = append(args, "--model", r.Model)
	}
	if strings.HasPrefix(spec.Prompt, "-") {
		return nil, fmt.Errorf("prompt must not start with '-'")
	}
	return append(args, spec.Prompt), nil
}

// CommandLine implements runtime.Runtime. The prompt is elided (it is stored on the task).
func (r *Runtime) CommandLine(spec runtime.RunSpec) string {
	args, err := r.Args(spec)
	if err != nil {
		return r.Bin
	}
	args[len(args)-1] = "<prompt>"
	return r.Bin + " " + strings.Join(args, " ")
}

// Start implements runtime.Runtime.
func (r *Runtime) Start(_ context.Context, spec runtime.RunSpec) (runtime.Handle, error) {
	if spec.WorkDir == "" || spec.StdoutPath == "" || spec.StderrPath == "" {
		return nil, fmt.Errorf("claudecode: WorkDir, StdoutPath and StderrPath are required")
	}
	args, err := r.Args(spec)
	if err != nil {
		return nil, err
	}
	p, err := procutil.Start(procutil.Spec{
		Path: r.Bin, Args: args, Dir: spec.WorkDir,
		Env:        procutil.FilterEnv(r.Env(), envAllow),
		StdoutPath: spec.StdoutPath, StderrPath: spec.StderrPath,
	})
	if err != nil {
		return nil, fmt.Errorf("start %s: %w", r.Bin, err)
	}
	h := &handle{proc: p, pid: p.PID, pgid: p.PGID, startedAt: p.StartedAt, events: make(chan runtime.Event, 256), sessionID: spec.SessionID}
	h.start(spec.StdoutPath, spec.StderrPath, 0, 0)
	return h, nil
}

// adoptPoll is how often an adopted process is checked for exit.
const adoptPoll = 500 * time.Millisecond

// Adopt implements runtime.Runtime.
func (r *Runtime) Adopt(rec runtime.ProcessRecord) (runtime.Handle, error) {
	if rec.PID <= 0 || rec.ProcStartedAt == "" || rec.StdoutPath == "" || rec.StderrPath == "" {
		return nil, fmt.Errorf("claudecode: adopt needs PID, start time and output paths")
	}
	w := procutil.Watch(rec.PID, rec.PGID, rec.ProcStartedAt, adoptPoll)
	h := &handle{proc: w, pid: rec.PID, pgid: rec.PGID, startedAt: rec.ProcStartedAt, events: make(chan runtime.Event, 256), sessionID: rec.SessionID}
	h.start(rec.StdoutPath, rec.StderrPath, rec.StdoutOffset, rec.StderrOffset)
	return h, nil
}

// proc is a started (*procutil.Process) or adopted (*procutil.Watched) process.
type proc interface {
	Done() <-chan struct{}
	Wait() (int, error)
	Stop(grace time.Duration)
}

type handle struct {
	proc      proc
	pid, pgid int
	startedAt string
	events    chan runtime.Event
	wg        sync.WaitGroup
	sessionID string

	mu     sync.Mutex
	result *resultEvent
}

// start follows both output files. Output is followed until the process
// exits, not until a context ends, so lines written during the stop grace
// period (including the final result with its cost) are kept. Callers stop the
// process when their context ends.
func (h *handle) start(stdout, stderr string, stdoutSkip, stderrSkip int64) {
	h.wg.Add(2)
	go h.follow(stdout, "stdout", stdoutSkip)
	go h.follow(stderr, "stderr", stderrSkip)
	go func() { h.wg.Wait(); close(h.events) }()
}

func (h *handle) PID() int                     { return h.pid }
func (h *handle) PGID() int                    { return h.pgid }
func (h *handle) ProcStartedAt() string        { return h.startedAt }
func (h *handle) Events() <-chan runtime.Event { return h.events }
func (h *handle) Stop(grace time.Duration)     { h.proc.Stop(grace) }

func (h *handle) Wait() (runtime.Result, error) {
	code, err := h.proc.Wait()
	h.wg.Wait()
	res := runtime.Result{ExitCode: code, SessionID: h.sessionID}
	h.mu.Lock()
	rv := h.result
	h.mu.Unlock()
	if rv == nil {
		res.ErrorMessage = fmt.Sprintf("agent exited with code %d without a result", code)
		return res, err
	}
	res.Reason = rv.Subtype
	res.BudgetHit = rv.Subtype == "error_max_budget_usd"
	res.CostUSD = rv.TotalCostUSD
	if rv.SessionID != "" {
		res.SessionID = rv.SessionID
	}
	res.Summary = rv.Result
	// The result event is authoritative. The CLI can exit non-zero after a
	// successful result (e.g. 143 when it tears down its own background tasks
	// with a process-group signal), so the exit code alone does not mean failure.
	res.Success = !rv.IsError && rv.Subtype == "success"
	if !res.Success {
		msg := strings.Join(rv.Errors, "; ")
		if msg == "" {
			msg = fmt.Sprintf("agent finished with %q (exit code %d)", rv.Subtype, code)
		}
		res.ErrorMessage = msg
	}
	return res, err
}

// follow tails a file the child writes to, emitting one event per complete
// line, until the process has exited and the file is fully read. Lines ending
// at or before skip were already persisted: they are parsed only to pick up
// the result, and no events are emitted for them.
func (h *handle) follow(path, stream string, skip int64) {
	defer h.wg.Done()
	f, err := os.Open(path) //nolint:gosec // path is created by the orchestrator under its logs dir
	if err != nil {
		h.emit(runtime.Event{TS: time.Now().UTC(), Stream: "stderr", Kind: "raw", Content: "open log: " + err.Error()})
		return
	}
	defer f.Close()

	var pending []byte
	var pos int64 // file offset just past pending
	buf := make([]byte, 64<<10)
	exited := false
	for {
		n, _ := f.Read(buf)
		if n > 0 {
			pending = append(pending, buf[:n]...)
			pos += int64(n)
			for {
				i := indexNewline(pending)
				if i < 0 {
					break
				}
				end := pos - int64(len(pending)) + int64(i) + 1
				h.handleLine(stream, pending[:i], end, end <= skip)
				pending = pending[i+1:]
			}
			continue
		}
		if exited {
			// EOF after exit: everything the child wrote has been read.
			if len(pending) > 0 {
				h.handleLine(stream, pending, pos, pos <= skip)
			}
			return
		}
		select {
		case <-h.proc.Done():
			exited = true // one more read pass to drain the tail
		case <-time.After(150 * time.Millisecond):
		}
	}
}

func indexNewline(b []byte) int {
	for i, c := range b {
		if c == '\n' {
			return i
		}
	}
	return -1
}

func (h *handle) handleLine(stream string, line []byte, offset int64, seen bool) {
	now := time.Now().UTC()
	if stream == "stderr" {
		if s := strings.TrimRight(string(line), "\r"); s != "" && !seen {
			h.emit(runtime.Event{TS: now, Stream: stream, Kind: "raw", Content: s, Offset: offset})
		}
		return
	}
	evs, res := parseLine(line)
	if res != nil {
		h.mu.Lock()
		h.result = res
		h.mu.Unlock()
	}
	if seen {
		return
	}
	for i, e := range evs {
		e.TS, e.Stream = now, stream
		// Only the line's last event advances the offset: if a batch boundary
		// splits a line, its earlier events may be re-emitted after adoption
		// (a duplicate) but are never lost.
		if i == len(evs)-1 {
			e.Offset = offset
		}
		h.emit(e)
	}
}

func (h *handle) emit(e runtime.Event) { h.events <- e }

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
