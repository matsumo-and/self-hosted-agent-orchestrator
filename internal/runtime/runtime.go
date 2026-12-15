// Package runtime defines the boundary between the orchestrator and an agent CLI
// (Claude Code today, others later). Nothing outside runtime/<impl> may depend
// on a specific agent's flags or output format.
package runtime

import (
	"context"
	"time"
)

// Mode controls what the agent is permitted to do.
type Mode string

// Modes.
const (
	ModeReadOnly Mode = "read_only" // research / planning
	ModeEdit     Mode = "edit"      // may modify files in WorkDir
)

// RunSpec is one agent invocation.
type RunSpec struct {
	WorkDir      string // the only directory the agent works in
	Prompt       string
	SessionID    string // new session id (UUID) or, with Resume, the session to continue
	Resume       bool
	Mode         Mode
	MaxBudgetUSD float64
	StdoutPath   string // raw agent output is written here by the child process
	StderrPath   string
}

// Event is a normalized piece of agent output.
type Event struct {
	TS      time.Time
	Stream  string // stdout / stderr
	Kind    string // system / text / tool_use / tool_result / result / raw
	Content string
	// Offset is the byte offset in the stream's output file just past the line
	// this event came from (0 for events not read from the file).
	Offset int64
}

// ProcessRecord identifies an invocation started by a previous orchestrator
// process, as recorded in the database.
type ProcessRecord struct {
	PID           int
	PGID          int
	ProcStartedAt string
	SessionID     string
	StdoutPath    string
	StderrPath    string
	// Output before these offsets has already been persisted; it is re-read
	// only to find the final result, and no events are emitted for it.
	StdoutOffset int64
	StderrOffset int64
}

// Result summarizes a finished invocation.
type Result struct {
	ExitCode     int
	Success      bool    // agent reported success (not just exit 0)
	Reason       string  // runtime-specific terminal reason, e.g. "error_max_budget_usd"
	BudgetHit    bool    // stopped because the spend limit was reached
	CostUSD      float64 // total reported cost, 0 if unknown
	SessionID    string
	Summary      string // final message from the agent
	ErrorMessage string
}

// Handle is a running invocation.
type Handle interface {
	PID() int
	PGID() int
	ProcStartedAt() string
	// Events streams output until the process exits and its output is drained, then closes.
	Events() <-chan Event
	// Wait blocks until the process exits and Events is closed.
	Wait() (Result, error)
	// Stop terminates the process group (SIGTERM, then SIGKILL after grace).
	Stop(grace time.Duration)
}

// Runtime starts agent invocations.
type Runtime interface {
	Name() string
	Start(ctx context.Context, spec RunSpec) (Handle, error)
	// Adopt re-attaches to an invocation started before an orchestrator
	// restart. The process may already have exited; its output files are still
	// read to the end and the result taken from them. The exit code is unknown
	// (-1), so success is decided by the agent's own result.
	Adopt(rec ProcessRecord) (Handle, error)
	// CommandLine renders the command for audit logs (no secrets).
	CommandLine(spec RunSpec) string
}
