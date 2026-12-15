package api

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/schedule"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/store"
)

type scheduleDTO struct {
	ID            string     `json:"id"`
	RepositoryID  string     `json:"repository_id"`
	Title         string     `json:"title"`
	Instruction   string     `json:"instruction"`
	Cron          string     `json:"cron"`
	Enabled       bool       `json:"enabled"`
	Research      bool       `json:"research"`
	TimeoutSec    int        `json:"timeout_sec"`
	BudgetUSD     float64    `json:"budget_usd"`
	MaxIterations int        `json:"max_iterations"`
	NextRunAt     *time.Time `json:"next_run_at"`
	LastRunAt     *time.Time `json:"last_run_at"`
	LastTaskID    string     `json:"last_task_id"`
	CreatedAt     time.Time  `json:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at"`
}

func toScheduleDTO(sc *store.Schedule) scheduleDTO {
	return scheduleDTO{sc.ID, sc.RepositoryID, sc.Title, sc.Instruction, sc.Cron, sc.Enabled, sc.Research, sc.TimeoutSec,
		sc.BudgetUSD, sc.MaxIterations, sc.NextRunAt, sc.LastRunAt, sc.LastTaskID, sc.CreatedAt, sc.UpdatedAt}
}

type scheduleInput struct {
	RepositoryID  *string  `json:"repository_id"`
	Title         *string  `json:"title"`
	Instruction   *string  `json:"instruction"`
	Cron          *string  `json:"cron"`
	Enabled       *bool    `json:"enabled"`
	Research      *bool    `json:"research"`
	TimeoutSec    *int     `json:"timeout_sec"`
	BudgetUSD     *float64 `json:"budget_usd"`
	MaxIterations *int     `json:"max_iterations"`
}

// apply copies in onto sc, validates the result and computes the next run.
// It returns a validation message, or "".
func (in scheduleInput) apply(sc *store.Schedule, now time.Time) string {
	if in.Title != nil {
		sc.Title = strings.TrimSpace(*in.Title)
	}
	if in.Instruction != nil {
		sc.Instruction = strings.TrimSpace(*in.Instruction)
	}
	if in.Cron != nil {
		sc.Cron = strings.Join(strings.Fields(*in.Cron), " ")
	}
	if in.Enabled != nil {
		sc.Enabled = *in.Enabled
	}
	if in.Research != nil {
		sc.Research = *in.Research
	}
	if in.TimeoutSec != nil {
		sc.TimeoutSec = *in.TimeoutSec
	}
	if in.BudgetUSD != nil {
		sc.BudgetUSD = *in.BudgetUSD
	}
	if in.MaxIterations != nil {
		sc.MaxIterations = *in.MaxIterations
	}
	switch {
	case sc.Title == "" || utf8.RuneCountInString(sc.Title) > maxTitle:
		return "title must be 1-200 characters"
	case sc.Instruction == "" || utf8.RuneCountInString(sc.Instruction) > maxInstruction:
		return "instruction must be 1-20000 characters"
	case sc.MaxIterations < 1 || sc.MaxIterations > maxIterations:
		return "max_iterations must be 1-10"
	case sc.TimeoutSec < 60 || sc.TimeoutSec > int(maxTimeout.Seconds()):
		return "timeout_sec must be 60-86400"
	case sc.BudgetUSD <= 0 || sc.BudgetUSD > maxBudgetUSD:
		return "budget_usd must be > 0 and <= 100"
	}
	next, err := schedule.NextRun(sc.Cron, now)
	if err != nil {
		return "cron: " + err.Error()
	}
	if next == nil {
		return "cron: the expression never matches a date"
	}
	// A schedule is a standing paid job: keep runs at least MinInterval apart.
	if gap := schedule.MinGap(sc.Cron, now); gap > 0 && gap < schedule.MinInterval {
		return fmt.Sprintf("cron: runs must be at least %v apart (this one runs every %v)", schedule.MinInterval, gap)
	}
	sc.NextRunAt = nil
	if sc.Enabled {
		sc.NextRunAt = next
	}
	return ""
}

func (s *Server) listSchedules(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListSchedules(r.Context())
	if err != nil {
		s.storeError(w, err)
		return
	}
	out := make([]scheduleDTO, 0, len(list))
	for _, sc := range list {
		out = append(out, toScheduleDTO(sc))
	}
	writeJSON(w, http.StatusOK, map[string]any{"schedules": out})
}

func (s *Server) getSchedule(w http.ResponseWriter, r *http.Request) {
	sc, err := s.store.GetSchedule(r.Context(), r.PathValue("id"))
	if err != nil {
		s.storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toScheduleDTO(sc))
}

func (s *Server) createSchedule(w http.ResponseWriter, r *http.Request) {
	var in scheduleInput
	if !decode(w, r, &in) {
		return
	}
	if in.RepositoryID == nil {
		writeError(w, http.StatusBadRequest, "validation_error", "repository_id is required")
		return
	}
	if _, err := s.store.GetRepository(r.Context(), *in.RepositoryID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusBadRequest, "validation_error", "repository not found")
			return
		}
		s.storeError(w, err)
		return
	}
	d := s.opts.Defaults
	sc := &store.Schedule{RepositoryID: *in.RepositoryID, Enabled: true, Research: d.Research,
		TimeoutSec: int(d.Timeout.Seconds()), BudgetUSD: d.BudgetUSD, MaxIterations: d.MaxIterations}
	if msg := in.apply(sc, time.Now()); msg != "" {
		writeError(w, http.StatusBadRequest, "validation_error", msg)
		return
	}
	if err := s.store.CreateSchedule(r.Context(), sc); err != nil {
		s.storeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, toScheduleDTO(sc))
}

func (s *Server) updateSchedule(w http.ResponseWriter, r *http.Request) {
	var in scheduleInput
	if !decode(w, r, &in) {
		return
	}
	if in.RepositoryID != nil {
		writeError(w, http.StatusBadRequest, "validation_error", "repository_id cannot be changed")
		return
	}
	sc, err := s.store.GetSchedule(r.Context(), r.PathValue("id"))
	if err != nil {
		s.storeError(w, err)
		return
	}
	// The next run is recomputed from now, so an edit never fires a run that
	// was due before it.
	if msg := in.apply(sc, time.Now()); msg != "" {
		writeError(w, http.StatusBadRequest, "validation_error", msg)
		return
	}
	if err := s.store.UpdateSchedule(r.Context(), sc); err != nil {
		s.storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toScheduleDTO(sc))
}

func (s *Server) deleteSchedule(w http.ResponseWriter, r *http.Request) {
	if err := s.store.DeleteSchedule(r.Context(), r.PathValue("id")); err != nil {
		s.storeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
