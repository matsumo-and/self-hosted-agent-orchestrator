// Package task defines the task domain model and its state machine.
// It is pure logic with no I/O so that every transition rule is unit-testable.
package task

import (
	"errors"
	"fmt"
	"time"
)

// State is the lifecycle state of a task.
type State string

// Task states. See docs/state-machine.md.
const (
	Pending         State = "PENDING"
	Researching     State = "RESEARCHING"
	Implementing    State = "IMPLEMENTING"
	Verifying       State = "VERIFYING"
	CreatingPR      State = "CREATING_PR"
	WaitingApproval State = "WAITING_APPROVAL"
	Completed       State = "COMPLETED"
	Failed          State = "FAILED"
	Cancelled       State = "CANCELLED"
)

// AllStates lists every state, in lifecycle order.
var AllStates = []State{
	Pending, Researching, Implementing, Verifying, CreatingPR,
	WaitingApproval, Completed, Failed, Cancelled,
}

// transitions is the single source of truth for allowed state changes.
var transitions = map[State][]State{
	Pending:         {Researching, Implementing, Cancelled},
	Researching:     {Implementing, Failed, Cancelled},
	Implementing:    {Verifying, CreatingPR, Completed, Failed, Cancelled},
	Verifying:       {CreatingPR, Implementing, WaitingApproval, Completed, Failed, Cancelled},
	CreatingPR:      {Completed, WaitingApproval, Failed, Cancelled},
	WaitingApproval: {Implementing, CreatingPR, Failed, Cancelled},
	Failed:          {Pending},
	Cancelled:       {Pending},
	Completed:       {},
}

// Valid reports whether s is a known state.
func (s State) Valid() bool {
	_, ok := transitions[s]
	return ok
}

// Terminal reports whether no work is in progress or queued for a task in state s.
// FAILED and CANCELLED are terminal even though they can be retried.
func (s State) Terminal() bool {
	return s == Completed || s == Failed || s == Cancelled
}

// Active reports whether a worker may be executing the task in state s.
func (s State) Active() bool {
	switch s {
	case Researching, Implementing, Verifying, CreatingPR:
		return true
	}
	return false
}

// CanTransition reports whether moving from one state to another is allowed.
func CanTransition(from, to State) bool {
	for _, s := range transitions[from] {
		if s == to {
			return true
		}
	}
	return false
}

// ErrInvalidTransition is returned when a transition is not allowed by the state machine.
type ErrInvalidTransition struct {
	From, To State
}

func (e *ErrInvalidTransition) Error() string {
	return fmt.Sprintf("invalid transition %s -> %s", e.From, e.To)
}

// CheckTransition returns *ErrInvalidTransition when from -> to is not allowed.
func CheckTransition(from, to State) error {
	if !CanTransition(from, to) {
		return &ErrInvalidTransition{From: from, To: to}
	}
	return nil
}

// ErrorCode is a machine-readable failure reason.
type ErrorCode string

// Failure reasons.
const (
	ErrTimeout             ErrorCode = "timeout"
	ErrBudgetExceeded      ErrorCode = "budget_exceeded"
	ErrMaxIterations       ErrorCode = "max_iterations"
	ErrAgent               ErrorCode = "agent_error"
	ErrOrchestratorRestart ErrorCode = "orchestrator_restart"
	ErrGit                 ErrorCode = "git_error"
	ErrVerify              ErrorCode = "verify_error"
	ErrSetup               ErrorCode = "setup_error"
	ErrGitHub              ErrorCode = "github_error"
	ErrRejected            ErrorCode = "rejected"
	ErrInternal            ErrorCode = "internal_error"
)

// Task is a unit of work given to an agent.
type Task struct {
	ID           string
	Title        string
	Instruction  string
	RepositoryID string
	Runtime      string
	State        State
	Priority     int
	Source       string
	// SourceRef identifies what created the task, e.g. "github.com/o/r#12" for an issue.
	SourceRef      string
	BaseBranch     string
	Branch         string
	WorktreePath   string
	PRURL          string
	Attempt        int
	Iteration      int
	MaxIterations  int
	TimeoutSec     int
	BudgetUSD      float64
	CostUSD        float64
	AgentSessionID string
	// Research runs a read-only planning phase before implementation.
	Research bool
	// Plan is the research phase's output (redacted).
	Plan string
	// CommitSHA is the branch head the orchestrator delivered (committed, and pushed with a PR).
	CommitSHA string
	// WorktreeRemovedAt is set once the attempt's worktree was removed.
	WorktreeRemovedAt *time.Time
	// LogsPurgedAt is set when logs were deleted after the retention period.
	LogsPurgedAt    *time.Time
	ErrorCode       ErrorCode
	ErrorMessage    string
	CancelRequested bool
	Version         int
	CreatedAt       time.Time
	StartedAt       *time.Time
	FinishedAt      *time.Time
	UpdatedAt       time.Time
}

// Repository is a locally cloned git repository tasks can run against.
type Repository struct {
	ID            string
	Name          string
	LocalPath     string
	DefaultBranch string
	RemoteURL     string
	SetupCommand  string
	VerifyCommand string
	// CreatePR makes the orchestrator push the task branch and open a draft PR.
	CreatePR bool
	// MaxConcurrent limits how many of the repository's tasks run at once; 0 means no limit.
	MaxConcurrent int
	// RequireApproval holds finished work in WAITING_APPROVAL (committed, not
	// pushed) until a person approves or rejects it.
	RequireApproval bool
	// IssueLabel, when set, imports open issues with this label as tasks.
	IssueLabel string
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// Errors for operations that need a task to be idle.
var (
	ErrRunning     = errors.New("task is running")
	ErrNotFinished = errors.New("task has not finished")
	// ErrNoWorktree means the task's worktree is gone (removed or missing).
	ErrNoWorktree = errors.New("worktree is missing")
	// ErrStaleReview means an approval names a commit that is not the task's.
	ErrStaleReview = errors.New("reviewed commit is not the task's commit")
)
