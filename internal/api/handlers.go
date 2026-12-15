package api

import (
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/config"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/github"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/gitwt"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/store"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/task"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/worker"
)

// Limits for user-supplied values.
const (
	maxTitle       = 200
	maxInstruction = 20000
	maxTimeout     = 24 * time.Hour
	maxBudgetUSD   = 100.0
	maxIterations  = 10
)

// --- DTOs ---

type repoDTO struct {
	ID              string    `json:"id"`
	Name            string    `json:"name"`
	LocalPath       string    `json:"local_path"`
	DefaultBranch   string    `json:"default_branch"`
	RemoteURL       string    `json:"remote_url"`
	SetupCommand    string    `json:"setup_command"`
	VerifyCommand   string    `json:"verify_command"`
	CreatePR        bool      `json:"create_pr"`
	MaxConcurrent   int       `json:"max_concurrent"`
	RequireApproval bool      `json:"require_approval"`
	IssueLabel      string    `json:"issue_label"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
}

func toRepoDTO(r *task.Repository) repoDTO {
	return repoDTO{r.ID, r.Name, r.LocalPath, r.DefaultBranch, r.RemoteURL, r.SetupCommand, r.VerifyCommand, r.CreatePR, r.MaxConcurrent, r.RequireApproval, r.IssueLabel, r.CreatedAt, r.UpdatedAt}
}

type taskDTO struct {
	ID           string     `json:"id"`
	Title        string     `json:"title"`
	Instruction  string     `json:"instruction"`
	RepositoryID string     `json:"repository_id"`
	Runtime      string     `json:"runtime"`
	Source       string     `json:"source"`
	SourceRef    string     `json:"source_ref"`
	State        task.State `json:"state"`
	Priority     int        `json:"priority"`
	BaseBranch   string     `json:"base_branch"`
	Branch       string     `json:"branch"`
	WorktreePath string     `json:"worktree_path"`
	PRURL        string     `json:"pr_url"`
	CommitSHA    string     `json:"commit_sha"`
	// WorktreeRemovedAt is set once the attempt's worktree was deleted.
	WorktreeRemovedAt *time.Time `json:"worktree_removed_at"`
	Attempt           int        `json:"attempt"`
	Version           int        `json:"version"`
	Research          bool       `json:"research"`
	Plan              string     `json:"plan"`
	LogsPurgedAt      *time.Time `json:"logs_purged_at"`
	Iteration         int        `json:"iteration"`
	Limits            struct {
		MaxIterations int     `json:"max_iterations"`
		TimeoutSec    int     `json:"timeout_sec"`
		BudgetUSD     float64 `json:"budget_usd"`
	} `json:"limits"`
	CostUSD         float64    `json:"cost_usd"`
	Error           *apiError  `json:"error"`
	CancelRequested bool       `json:"cancel_requested"`
	CreatedAt       time.Time  `json:"created_at"`
	StartedAt       *time.Time `json:"started_at"`
	FinishedAt      *time.Time `json:"finished_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
}

func toTaskDTO(t *task.Task) taskDTO {
	d := taskDTO{
		ID: t.ID, Title: t.Title, Instruction: t.Instruction, RepositoryID: t.RepositoryID, Runtime: t.Runtime, Source: t.Source, SourceRef: t.SourceRef,
		State: t.State, Priority: t.Priority, BaseBranch: t.BaseBranch, Branch: t.Branch, WorktreePath: t.WorktreePath,
		PRURL: t.PRURL, CommitSHA: t.CommitSHA, WorktreeRemovedAt: t.WorktreeRemovedAt, Attempt: t.Attempt, Version: t.Version, Research: t.Research, Plan: t.Plan, LogsPurgedAt: t.LogsPurgedAt, Iteration: t.Iteration, CostUSD: t.CostUSD, CancelRequested: t.CancelRequested,
		CreatedAt: t.CreatedAt, StartedAt: t.StartedAt, FinishedAt: t.FinishedAt, UpdatedAt: t.UpdatedAt,
	}
	d.Limits.MaxIterations, d.Limits.TimeoutSec, d.Limits.BudgetUSD = t.MaxIterations, t.TimeoutSec, t.BudgetUSD
	if t.ErrorCode != "" {
		d.Error = &apiError{Code: string(t.ErrorCode), Message: t.ErrorMessage}
	}
	return d
}

// --- repositories ---

func (s *Server) listRepos(w http.ResponseWriter, r *http.Request) {
	repos, err := s.store.ListRepositories(r.Context())
	if err != nil {
		s.storeError(w, err)
		return
	}
	out := make([]repoDTO, len(repos))
	for i, rp := range repos {
		out[i] = toRepoDTO(rp)
	}
	writeJSON(w, http.StatusOK, map[string]any{"repositories": out})
}

func (s *Server) getRepo(w http.ResponseWriter, r *http.Request) {
	rp, err := s.store.GetRepository(r.Context(), r.PathValue("id"))
	if err != nil {
		s.storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toRepoDTO(rp))
}

type repoInput struct {
	Name            *string `json:"name"`
	LocalPath       *string `json:"local_path"`
	DefaultBranch   *string `json:"default_branch"`
	SetupCommand    *string `json:"setup_command"`
	VerifyCommand   *string `json:"verify_command"`
	CreatePR        *bool   `json:"create_pr"`
	MaxConcurrent   *int    `json:"max_concurrent"`
	RequireApproval *bool   `json:"require_approval"`
	IssueLabel      *string `json:"issue_label"`
}

func (s *Server) createRepo(w http.ResponseWriter, r *http.Request) {
	var in repoInput
	if !decode(w, r, &in) {
		return
	}
	if in.LocalPath == nil || *in.LocalPath == "" {
		writeError(w, http.StatusBadRequest, "validation_error", "local_path is required")
		return
	}
	root, err := s.validateRepoPath(r, *in.LocalPath)
	if err != nil {
		writeError(w, http.StatusBadRequest, "validation_error", err.Error())
		return
	}
	rp := &task.Repository{LocalPath: root, Name: filepath.Base(root), DefaultBranch: "main", RemoteURL: gitwt.RemoteURL(r.Context(), root)}
	if !applyRepoInput(w, rp, in) {
		return
	}
	if err := s.store.CreateRepository(r.Context(), rp); err != nil {
		s.storeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, toRepoDTO(rp))
}

func (s *Server) updateRepo(w http.ResponseWriter, r *http.Request) {
	var in repoInput
	if !decode(w, r, &in) {
		return
	}
	if in.LocalPath != nil {
		writeError(w, http.StatusBadRequest, "validation_error", "local_path cannot be changed; register a new repository")
		return
	}
	rp, err := s.store.GetRepository(r.Context(), r.PathValue("id"))
	if err != nil {
		s.storeError(w, err)
		return
	}
	if !applyRepoInput(w, rp, in) {
		return
	}
	if err := s.store.UpdateRepository(r.Context(), rp); err != nil {
		s.storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toRepoDTO(rp))
}

func applyRepoInput(w http.ResponseWriter, rp *task.Repository, in repoInput) bool {
	if in.Name != nil {
		rp.Name = strings.TrimSpace(*in.Name)
	}
	if in.DefaultBranch != nil {
		rp.DefaultBranch = strings.TrimSpace(*in.DefaultBranch)
	}
	if in.SetupCommand != nil {
		rp.SetupCommand = strings.TrimSpace(*in.SetupCommand)
	}
	if in.VerifyCommand != nil {
		rp.VerifyCommand = strings.TrimSpace(*in.VerifyCommand)
	}
	if in.CreatePR != nil {
		rp.CreatePR = *in.CreatePR
	}
	if in.MaxConcurrent != nil {
		rp.MaxConcurrent = *in.MaxConcurrent
	}
	if in.RequireApproval != nil {
		rp.RequireApproval = *in.RequireApproval
	}
	if in.IssueLabel != nil {
		rp.IssueLabel = strings.TrimSpace(*in.IssueLabel)
	}
	switch {
	case !validLabel(rp.IssueLabel):
		writeError(w, http.StatusBadRequest, "validation_error", "issue_label must be at most 50 characters, without commas or control characters")
	case rp.IssueLabel != "" && github.RepoFromRemote(rp.RemoteURL) == "":
		writeError(w, http.StatusBadRequest, "validation_error", "issue_label needs a GitHub origin remote")
	case rp.MaxConcurrent < 0 || rp.MaxConcurrent > config.MaxWorkersLimit:
		writeError(w, http.StatusBadRequest, "validation_error", fmt.Sprintf("max_concurrent must be 0 (no limit) to %d", config.MaxWorkersLimit))
	case rp.CreatePR && rp.RemoteURL == "":
		writeError(w, http.StatusBadRequest, "validation_error", "create_pr needs an origin remote; add one to the repository and register it again")
	case !validCommand(rp.SetupCommand) || !validCommand(rp.VerifyCommand):
		writeError(w, http.StatusBadRequest, "validation_error", "setup_command and verify_command must be valid UTF-8, at most 4096 bytes, without NUL")
	case rp.Name == "" || len(rp.Name) > maxTitle:
		writeError(w, http.StatusBadRequest, "validation_error", "name must be 1-200 characters")
	case !validBranch(rp.DefaultBranch):
		writeError(w, http.StatusBadRequest, "validation_error", "invalid default_branch")
	default:
		return true
	}
	return false
}

// validLabel checks a GitHub label name ("" turns issue import off). A comma
// would make the API match several labels.
func validLabel(l string) bool {
	if utf8.RuneCountInString(l) > 50 || !utf8.ValidString(l) || strings.Contains(l, ",") {
		return false
	}
	for _, r := range l {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// validCommand checks a repository command (run with /bin/sh -c in the worktree).
func validCommand(c string) bool {
	return len(c) <= 4096 && !strings.ContainsRune(c, 0) && utf8.ValidString(c)
}

func (s *Server) deleteRepo(w http.ResponseWriter, r *http.Request) {
	if err := s.store.DeleteRepository(r.Context(), r.PathValue("id")); err != nil {
		if errors.Is(err, store.ErrConflict) {
			writeError(w, http.StatusConflict, "conflict", "repository has tasks")
			return
		}
		s.storeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// validateRepoPath requires an absolute git repository root inside an allowed root.
func (s *Server) validateRepoPath(r *http.Request, p string) (string, error) {
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("local_path must be absolute")
	}
	root, err := gitwt.RepoRoot(r.Context(), p)
	if err != nil {
		return "", err
	}
	for _, allowed := range s.opts.AllowedRoots {
		a, err := filepath.EvalSymlinks(allowed)
		if err != nil {
			continue
		}
		if rel, err := filepath.Rel(a, root); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return root, nil
		}
	}
	return "", fmt.Errorf("local_path must be under one of ORCH_ALLOWED_REPO_ROOTS")
}

func validBranch(b string) bool {
	if b == "" || len(b) > 200 || strings.HasPrefix(b, "-") || strings.Contains(b, "..") {
		return false
	}
	for _, c := range b {
		if c <= ' ' || strings.ContainsRune("~^:?*[\\", c) {
			return false
		}
	}
	return true
}

// --- tasks ---

func (s *Server) listTasks(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := store.TaskFilter{RepositoryID: q.Get("repository_id"), Before: q.Get("cursor")}
	for _, st := range strings.Split(q.Get("state"), ",") {
		if st == "" {
			continue
		}
		if !task.State(st).Valid() {
			writeError(w, http.StatusBadRequest, "validation_error", "unknown state "+st)
			return
		}
		f.States = append(f.States, task.State(st))
	}
	if l := q.Get("limit"); l != "" {
		n, err := strconv.Atoi(l)
		if err != nil || n < 1 || n > 200 {
			writeError(w, http.StatusBadRequest, "validation_error", "limit must be 1-200")
			return
		}
		f.Limit = n
	}
	tasks, err := s.store.ListTasks(r.Context(), f)
	if err != nil {
		s.storeError(w, err)
		return
	}
	out := make([]taskDTO, len(tasks))
	for i, t := range tasks {
		out[i] = toTaskDTO(t)
	}
	var next string
	if f.Limit > 0 && len(tasks) == f.Limit || f.Limit == 0 && len(tasks) == 50 {
		next = tasks[len(tasks)-1].ID
	}
	writeJSON(w, http.StatusOK, map[string]any{"tasks": out, "next_cursor": next})
}

func (s *Server) getTask(w http.ResponseWriter, r *http.Request) {
	t, err := s.store.GetTask(r.Context(), r.PathValue("id"))
	if err != nil {
		s.storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toTaskDTO(t))
}

type taskInput struct {
	Title         string   `json:"title"`
	Instruction   string   `json:"instruction"`
	RepositoryID  string   `json:"repository_id"`
	Runtime       string   `json:"runtime"`
	BaseBranch    string   `json:"base_branch"`
	Priority      int      `json:"priority"`
	MaxIterations *int     `json:"max_iterations"`
	TimeoutSec    *int     `json:"timeout_sec"`
	BudgetUSD     *float64 `json:"budget_usd"`
	Research      *bool    `json:"research"`
}

func (s *Server) createTask(w http.ResponseWriter, r *http.Request) {
	var in taskInput
	if !decode(w, r, &in) {
		return
	}
	in.Title = strings.TrimSpace(in.Title)
	in.Instruction = strings.TrimSpace(in.Instruction)
	bad := func(msg string) { writeError(w, http.StatusBadRequest, "validation_error", msg) }
	switch {
	case in.Title == "" || utf8.RuneCountInString(in.Title) > maxTitle:
		bad("title must be 1-200 characters")
		return
	case in.Instruction == "" || utf8.RuneCountInString(in.Instruction) > maxInstruction:
		bad("instruction must be 1-20000 characters")
		return
	case in.Priority < -100 || in.Priority > 100:
		bad("priority must be between -100 and 100")
		return
	}
	repo, err := s.store.GetRepository(r.Context(), in.RepositoryID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			bad("repository not found")
			return
		}
		s.storeError(w, err)
		return
	}
	d := s.opts.Defaults
	t := &task.Task{
		Title: in.Title, Instruction: in.Instruction, RepositoryID: repo.ID, Runtime: in.Runtime,
		Priority: in.Priority, Source: "ui", BaseBranch: in.BaseBranch,
		MaxIterations: d.MaxIterations, TimeoutSec: int(d.Timeout.Seconds()), BudgetUSD: d.BudgetUSD,
		Research: d.Research,
	}
	if in.Research != nil {
		t.Research = *in.Research
	}
	if t.Runtime == "" {
		t.Runtime = d.Runtime
	}
	if !s.opts.Workers.HasRuntime(t.Runtime) {
		bad("unknown runtime " + t.Runtime)
		return
	}
	if t.BaseBranch == "" {
		t.BaseBranch = repo.DefaultBranch
	}
	if !validBranch(t.BaseBranch) {
		bad("invalid base_branch")
		return
	}
	if in.MaxIterations != nil {
		if *in.MaxIterations < 1 || *in.MaxIterations > maxIterations {
			bad("max_iterations must be 1-10")
			return
		}
		t.MaxIterations = *in.MaxIterations
	}
	if in.TimeoutSec != nil {
		if *in.TimeoutSec < 60 || *in.TimeoutSec > int(maxTimeout.Seconds()) {
			bad("timeout_sec must be 60-86400")
			return
		}
		t.TimeoutSec = *in.TimeoutSec
	}
	if in.BudgetUSD != nil {
		if *in.BudgetUSD <= 0 || *in.BudgetUSD > maxBudgetUSD {
			bad("budget_usd must be > 0 and <= 100")
			return
		}
		t.BudgetUSD = *in.BudgetUSD
	}
	if err := s.store.CreateTask(r.Context(), t, store.ActorUser); err != nil {
		s.storeError(w, err)
		return
	}
	s.opts.Wake()
	writeJSON(w, http.StatusCreated, toTaskDTO(t))
}

func (s *Server) cancelTask(w http.ResponseWriter, r *http.Request) {
	t, err := s.opts.Workers.Cancel(r.Context(), r.PathValue("id"), store.ActorUser)
	if err != nil {
		s.storeError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, toTaskDTO(t))
}

func (s *Server) retryTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	cur, err := s.store.GetTask(r.Context(), id)
	if err != nil {
		s.storeError(w, err)
		return
	}
	if cur.State != task.Failed && cur.State != task.Cancelled {
		writeError(w, http.StatusConflict, "invalid_transition", fmt.Sprintf("only FAILED or CANCELLED tasks can be retried (task is %s)", cur.State))
		return
	}
	t, err := s.store.TransitionTask(r.Context(), id, store.Transition{From: cur.State, To: task.Pending, Actor: store.ActorUser, Message: "retry"})
	if err != nil {
		s.storeError(w, err)
		return
	}
	s.opts.Wake()
	writeJSON(w, http.StatusOK, toTaskDTO(t))
}

// cleanupTask removes a finished task's worktree (the branch is kept).
func (s *Server) cleanupTask(w http.ResponseWriter, r *http.Request) {
	t, err := s.opts.Workers.CleanupWorktree(r.Context(), r.PathValue("id"))
	switch {
	case errors.Is(err, task.ErrRunning), errors.Is(err, task.ErrNotFinished):
		writeError(w, http.StatusConflict, "invalid_state", err.Error())
	case errors.Is(err, gitwt.ErrDirty):
		writeError(w, http.StatusConflict, "worktree_dirty", "the worktree has uncommitted changes; commit or discard them first")
	case err != nil:
		s.storeError(w, err)
	default:
		writeJSON(w, http.StatusOK, toTaskDTO(t))
	}
}

func (s *Server) listExecutions(w http.ResponseWriter, r *http.Request) {
	if !s.taskExists(w, r) {
		return
	}
	execs, err := s.store.ListExecutions(r.Context(), r.PathValue("id"))
	if err != nil {
		s.storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"executions": execs})
}

func (s *Server) listEvents(w http.ResponseWriter, r *http.Request) {
	if !s.taskExists(w, r) {
		return
	}
	evs, err := s.store.ListTaskEvents(r.Context(), r.PathValue("id"))
	if err != nil {
		s.storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": evs})
}

func (s *Server) listLogs(w http.ResponseWriter, r *http.Request) {
	if !s.taskExists(w, r) {
		return
	}
	after, _ := strconv.ParseInt(r.URL.Query().Get("after_id"), 10, 64)
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	logs, err := s.store.ListLogs(r.Context(), r.PathValue("id"), after, limit)
	if err != nil {
		s.storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"logs": logs})
}

func (s *Server) taskExists(w http.ResponseWriter, r *http.Request) bool {
	if _, err := s.store.GetTask(r.Context(), r.PathValue("id")); err != nil {
		s.storeError(w, err)
		return false
	}
	return true
}

func (s *Server) listAllExecutions(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := store.ExecutionFilter{Before: q.Get("cursor"), Limit: 50}
	for _, st := range strings.Split(q.Get("status"), ",") {
		if st == "" {
			continue
		}
		if !store.ValidExecStatus(st) {
			writeError(w, http.StatusBadRequest, "validation_error", "unknown status "+st)
			return
		}
		f.Statuses = append(f.Statuses, st)
	}
	if l := q.Get("limit"); l != "" {
		n, err := strconv.Atoi(l)
		if err != nil || n < 1 || n > 200 {
			writeError(w, http.StatusBadRequest, "validation_error", "limit must be 1-200")
			return
		}
		f.Limit = n
	}
	execs, err := s.store.ListAllExecutions(r.Context(), f)
	if err != nil {
		s.storeError(w, err)
		return
	}
	var next string
	if len(execs) == f.Limit {
		next = execs[len(execs)-1].ID
	}
	writeJSON(w, http.StatusOK, map[string]any{"executions": execs, "next_cursor": next})
}

const maxComment = 4000

func (s *Server) approveTask(w http.ResponseWriter, r *http.Request) { s.decide(w, r, true) }
func (s *Server) rejectTask(w http.ResponseWriter, r *http.Request)  { s.decide(w, r, false) }

// decide records an approval decision on a task in WAITING_APPROVAL.
func (s *Server) decide(w http.ResponseWriter, r *http.Request, approve bool) {
	var in struct {
		Comment string `json:"comment"`
		// CommitSHA is the commit the reviewer saw (from GET /diff); required to approve.
		CommitSHA string `json:"commit_sha"`
	}
	if r.ContentLength != 0 && !decode(w, r, &in) {
		return
	}
	in.Comment = strings.TrimSpace(in.Comment)
	if len(in.Comment) > maxComment || !utf8.ValidString(in.Comment) || strings.ContainsRune(in.Comment, 0) {
		writeError(w, http.StatusBadRequest, "validation_error", fmt.Sprintf("comment must be valid UTF-8, at most %d bytes", maxComment))
		return
	}
	if approve && in.CommitSHA == "" {
		writeError(w, http.StatusBadRequest, "validation_error", "commit_sha (the reviewed commit) is required")
		return
	}
	t, err := s.opts.Workers.Decide(r.Context(), r.PathValue("id"), approve, in.CommitSHA, in.Comment, store.ActorUser)
	switch {
	case errors.Is(err, task.ErrStaleReview):
		writeError(w, http.StatusConflict, "stale_review", "the task's commit changed; review the diff again")
	case errors.Is(err, task.ErrNoWorktree):
		writeError(w, http.StatusConflict, "worktree_missing", "the task's worktree is gone; retry the task instead")
	case err != nil:
		s.storeError(w, err)
	default:
		writeJSON(w, http.StatusOK, toTaskDTO(t))
	}
}

type approvalDTO struct {
	ID        int64  `json:"id"`
	Attempt   int    `json:"attempt"`
	Decision  string `json:"decision"`
	CommitSHA string `json:"commit_sha"`
	Comment   string `json:"comment"`
	Actor     string `json:"actor"`
	CreatedAt string `json:"created_at"`
}

func (s *Server) listApprovals(w http.ResponseWriter, r *http.Request) {
	if !s.taskExists(w, r) {
		return
	}
	list, err := s.store.ListApprovals(r.Context(), r.PathValue("id"))
	if err != nil {
		s.storeError(w, err)
		return
	}
	out := make([]approvalDTO, 0, len(list))
	for _, a := range list {
		out = append(out, approvalDTO{a.ID, a.Attempt, a.Decision, a.CommitSHA, a.Comment, a.Actor, a.CreatedAt})
	}
	writeJSON(w, http.StatusOK, map[string]any{"approvals": out})
}

// taskDiff returns the committed changes of the task's branch against its
// base branch, for review before approval.
func (s *Server) taskDiff(w http.ResponseWriter, r *http.Request) {
	t, err := s.store.GetTask(r.Context(), r.PathValue("id"))
	if err != nil {
		s.storeError(w, err)
		return
	}
	if t.WorktreePath == "" || t.WorktreeRemovedAt != nil {
		writeError(w, http.StatusConflict, "worktree_missing", "the task has no worktree")
		return
	}
	if t.State.Active() {
		writeError(w, http.StatusConflict, "invalid_state", "the task is running")
		return
	}
	repo, err := s.store.GetRepository(r.Context(), t.RepositoryID)
	if err != nil {
		s.storeError(w, err)
		return
	}
	// The worktree's .git is agent-writable: only read it through the
	// registered repository's git directory.
	if err := gitwt.VerifyWorktree(r.Context(), repo.LocalPath, t.WorktreePath); err != nil {
		s.log.Warn("diff refused", "task_id", t.ID, "err", err)
		writeError(w, http.StatusConflict, "diff_failed", "the worktree does not belong to the repository")
		return
	}
	head, err := gitwt.Head(r.Context(), t.WorktreePath)
	if err != nil {
		writeError(w, http.StatusConflict, "diff_failed", "could not read HEAD")
		return
	}
	diff, truncated, err := gitwt.Diff(r.Context(), t.WorktreePath, t.BaseBranch)
	if err != nil {
		s.log.Warn("diff failed", "task_id", t.ID, "err", err)
		writeError(w, http.StatusConflict, "diff_failed", "could not compute the diff")
		return
	}
	// commit_sha is the HEAD the diff was computed from; approve with it.
	writeJSON(w, http.StatusOK, map[string]any{"base": t.BaseBranch, "commit_sha": head, "diff": worker.Redact(diff), "truncated": truncated})
}
