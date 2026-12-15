// Package backup keeps daily snapshots of the SQLite database.
package backup

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	prefix = "orchestrator-"
	suffix = ".db"
	layout = "20060102T150405Z"
	// Every is the minimum age of the newest snapshot before another is taken.
	Every = 24 * time.Hour
)

// Store is the subset of *store.Store a Runner needs.
type Store interface {
	Backup(ctx context.Context, dest string) error
}

// Runner takes a snapshot when the newest one is older than Every and keeps
// the newest Keep snapshots.
type Runner struct {
	Store Store
	Dir   string
	Keep  int
	Log   *slog.Logger
	Now   func() time.Time // for tests; defaults to time.Now
}

func (r *Runner) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// Run checks once immediately and then every interval until ctx ends.
func (r *Runner) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if _, err := r.MaybeBackup(ctx); err != nil && ctx.Err() == nil {
			r.Log.Error("database backup failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// MaybeBackup takes a snapshot if one is due and prunes old ones. It returns
// the new snapshot's path, or "" when none was due.
func (r *Runner) MaybeBackup(ctx context.Context) (string, error) {
	if r.Keep <= 0 {
		return "", nil
	}
	if err := os.MkdirAll(r.Dir, 0o700); err != nil {
		return "", err
	}
	snaps, err := r.list()
	if err != nil {
		return "", err
	}
	now := r.now().UTC()
	if len(snaps) > 0 && now.Sub(snaps[len(snaps)-1].at) < Every {
		return "", nil
	}
	path := filepath.Join(r.Dir, prefix+now.Format(layout)+suffix)
	if err := r.Store.Backup(ctx, path); err != nil {
		return "", err
	}
	r.Log.Info("database backup written", "path", path)
	snaps = append(snaps, snapshot{path: path, at: now})
	for len(snaps) > r.Keep {
		if err := os.Remove(snaps[0].path); err != nil && !os.IsNotExist(err) {
			return path, fmt.Errorf("prune %s: %w", snaps[0].path, err)
		}
		snaps = snaps[1:]
	}
	return path, nil
}

type snapshot struct {
	path string
	at   time.Time
}

// list returns the snapshots in Dir, oldest first. Other files are ignored.
func (r *Runner) list() ([]snapshot, error) {
	entries, err := os.ReadDir(r.Dir)
	if err != nil {
		return nil, err
	}
	var out []snapshot
	for _, e := range entries {
		name := e.Name()
		if !e.Type().IsRegular() || !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, suffix) {
			continue
		}
		at, err := time.Parse(layout, strings.TrimSuffix(strings.TrimPrefix(name, prefix), suffix))
		if err != nil {
			continue
		}
		out = append(out, snapshot{path: filepath.Join(r.Dir, name), at: at})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].at.Before(out[j].at) })
	return out, nil
}
