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
	h := &handle{proc: p, events: make(chan runtime.Event, 256), sessionID: spec.SessionID}
	h.wg.Add(2)
	// Output is followed until the process exits, not until ctx ends, so lines
	// written during the stop grace period (including the final result with its
	// cost) are kept. Callers stop the process when ctx ends.
	go h.follow(spec.StdoutPath, "stdout")
	go h.follow(spec.StderrPath, "stderr")
	go func() { h.wg.Wait(); close(h.events) }()
	return h, nil
}

type handle struct {
	proc      *procutil.Process
	events    chan runtime.Event
	wg        sync.WaitGroup
	sessionID string

	mu     sync.Mutex
	result *resultEvent
}

func (h *handle) PID() int                     { return h.proc.PID }
func (h *handle) PGID() int                    { return h.proc.PGID }
func (h *handle) ProcStartedAt() string        { return h.proc.StartedAt }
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
// line, until the process has exited and the file is fully read.
func (h *handle) follow(path, stream string) {
	defer h.wg.Done()
	f, err := os.Open(path) //nolint:gosec // path is created by the orchestrator under its logs dir
	if err != nil {
		h.emit(runtime.Event{TS: time.Now().UTC(), Stream: "stderr", Kind: "raw", Content: "open log: " + err.Error()})
		return
	}
	defer f.Close()

	var pending []byte
	buf := make([]byte, 64<<10)
	exited := false
	for {
		n, _ := f.Read(buf)
		if n > 0 {
			pending = append(pending, buf[:n]...)
			for {
				i := indexNewline(pending)
				if i < 0 {
					break
				}
				h.handleLine(stream, pending[:i])
				pending = pending[i+1:]
			}
			continue
		}
		if exited {
			// EOF after exit: everything the child wrote has been read.
			if len(pending) > 0 {
				h.handleLine(stream, pending)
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

func (h *handle) handleLine(stream string, line []byte) {
	now := time.Now().UTC()
	if stream == "stderr" {
		if s := strings.TrimRight(string(line), "\r"); s != "" {
			h.emit(runtime.Event{TS: now, Stream: stream, Kind: "raw", Content: s})
		}
		return
	}
	evs, res := parseLine(line)
	if res != nil {
		h.mu.Lock()
		h.result = res
		h.mu.Unlock()
	}
	for _, e := range evs {
		e.TS, e.Stream = now, stream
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
