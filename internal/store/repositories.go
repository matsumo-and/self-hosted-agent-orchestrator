package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/task"
)

const repoColumns = `id, name, local_path, default_branch, remote_url, setup_command, verify_command, created_at, updated_at, create_pr, max_concurrent, require_approval, issue_label`

func scanRepo(row interface{ Scan(...any) error }) (*task.Repository, error) {
	var r task.Repository
	var created, updated string
	err := row.Scan(&r.ID, &r.Name, &r.LocalPath, &r.DefaultBranch, &r.RemoteURL, &r.SetupCommand, &r.VerifyCommand, &created, &updated, &r.CreatePR, &r.MaxConcurrent, &r.RequireApproval, &r.IssueLabel)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	r.CreatedAt, r.UpdatedAt = parseTime(created), parseTime(updated)
	return &r, nil
}

// CreateRepository inserts r, assigning ID and timestamps.
func (s *Store) CreateRepository(ctx context.Context, r *task.Repository) error {
	r.ID = NewID()
	now := s.now()
	r.CreatedAt, r.UpdatedAt = now, now
	_, err := s.w.ExecContext(ctx, `INSERT INTO repositories (`+repoColumns+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		r.ID, r.Name, r.LocalPath, r.DefaultBranch, r.RemoteURL, r.SetupCommand, r.VerifyCommand, fmtTime(now), fmtTime(now), r.CreatePR, r.MaxConcurrent, r.RequireApproval, r.IssueLabel)
	return mapConstraint(err)
}

// GetRepository returns a repository by id.
func (s *Store) GetRepository(ctx context.Context, id string) (*task.Repository, error) {
	return scanRepo(s.r.QueryRowContext(ctx, `SELECT `+repoColumns+` FROM repositories WHERE id = ?`, id))
}

// ListRepositories returns all repositories ordered by name.
func (s *Store) ListRepositories(ctx context.Context) ([]*task.Repository, error) {
	rows, err := s.r.QueryContext(ctx, `SELECT `+repoColumns+` FROM repositories ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*task.Repository{}
	for rows.Next() {
		r, err := scanRepo(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// UpdateRepository saves mutable fields of r.
func (s *Store) UpdateRepository(ctx context.Context, r *task.Repository) error {
	r.UpdatedAt = s.now()
	res, err := s.w.ExecContext(ctx, `UPDATE repositories SET name=?, default_branch=?, remote_url=?, setup_command=?, verify_command=?, create_pr=?, max_concurrent=?, require_approval=?, issue_label=?, updated_at=? WHERE id=?`,
		r.Name, r.DefaultBranch, r.RemoteURL, r.SetupCommand, r.VerifyCommand, r.CreatePR, r.MaxConcurrent, r.RequireApproval, r.IssueLabel, fmtTime(r.UpdatedAt), r.ID)
	if err != nil {
		return mapConstraint(err)
	}
	return expectOne(res)
}

// DeleteRepository removes a repository that no task references.
func (s *Store) DeleteRepository(ctx context.Context, id string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks WHERE repository_id = ?`, id).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return ErrConflict
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM repositories WHERE id = ?`, id)
		if err != nil {
			return err
		}
		return expectOne(res)
	})
}

func expectOne(res sql.Result) error {
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func mapConstraint(err error) error {
	if err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed") {
		return ErrConflict
	}
	return err
}
