package store

import (
	"context"
	"database/sql"
	"errors"
)

// Approval decisions.
const (
	DecisionApproved = "approved"
	DecisionRejected = "rejected"
)

// Decision is an approval decision recorded with a transition.
type Decision struct {
	Kind    string // DecisionApproved or DecisionRejected
	Comment string
}

// Approval is a recorded decision.
type Approval struct {
	ID        int64
	TaskID    string
	Attempt   int
	Decision  string
	CommitSHA string
	Comment   string
	Actor     string
	CreatedAt string
}

// ApprovedCommit returns the commit approved by the latest decision on the
// attempt, or "" when the latest decision is not an approval (or there is none).
func (s *Store) ApprovedCommit(ctx context.Context, taskID string, attempt int) (string, error) {
	var decision, sha string
	err := s.r.QueryRowContext(ctx, `SELECT decision, commit_sha FROM approvals WHERE task_id = ? AND attempt = ?
		ORDER BY id DESC LIMIT 1`, taskID, attempt).Scan(&decision, &sha)
	if errors.Is(err, sql.ErrNoRows) || decision != DecisionApproved {
		return "", nil
	}
	return sha, err
}

// ListApprovals returns the decisions on a task, oldest first.
func (s *Store) ListApprovals(ctx context.Context, taskID string) ([]*Approval, error) {
	rows, err := s.r.QueryContext(ctx, `SELECT id, task_id, attempt, decision, commit_sha, comment, actor, created_at
		FROM approvals WHERE task_id = ? ORDER BY id`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Approval{}
	for rows.Next() {
		a := &Approval{}
		if err := rows.Scan(&a.ID, &a.TaskID, &a.Attempt, &a.Decision, &a.CommitSHA, &a.Comment, &a.Actor, &a.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
