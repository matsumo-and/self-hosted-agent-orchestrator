// Package retention deletes the logs of tasks that finished longer ago than
// the retention period. Tasks, executions and task events are kept; only
// log entries and raw output files go.
package retention

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/store"
)

// batch is how many tasks are purged per transaction, keeping write locks short.
const batch = 50

// Sweeper purges old logs.
type Sweeper struct {
	Store   *store.Store
	LogsDir string        // raw output files are only ever deleted below this directory
	Keep    time.Duration // logs of tasks finished longer ago than this are deleted; <= 0 disables
	Log     *slog.Logger
	Now     func() time.Time // for tests; defaults to time.Now
}

// Run sweeps once immediately and then every interval until ctx ends.
func (s *Sweeper) Run(ctx context.Context, interval time.Duration) {
	if s.Keep <= 0 {
		return
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if n, err := s.Sweep(ctx); err != nil {
			s.logger().Error("log retention sweep", "err", err)
		} else if n > 0 {
			s.logger().Info("purged old task logs", "tasks", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Sweep purges every eligible task and returns how many were purged.
func (s *Sweeper) Sweep(ctx context.Context) (int, error) {
	if s.Keep <= 0 {
		return 0, nil
	}
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	cutoff := now().Add(-s.Keep)
	total := 0
	for {
		purged, err := s.Store.PurgeLogs(ctx, cutoff, batch)
		if err != nil {
			return total, err
		}
		for _, p := range purged {
			s.removeFiles(p)
		}
		total += len(purged)
		if len(purged) < batch {
			return total, nil
		}
	}
}

// removeFiles deletes a purged task's raw files and then its log directory if
// it is empty. A file outside LogsDir is never touched. The directory may
// already hold a new attempt's live log (after a retry); os.Remove leaves a
// non-empty directory alone.
func (s *Sweeper) removeFiles(p store.PurgedLogs) {
	dirs := map[string]bool{}
	for _, f := range p.Files {
		if !s.within(f) {
			s.logger().Warn("not deleting log outside the logs dir", "task_id", p.TaskID, "path", f)
			continue
		}
		if err := os.Remove(f); err != nil && !errors.Is(err, fs.ErrNotExist) {
			s.logger().Warn("delete log file", "task_id", p.TaskID, "err", err)
		}
		dirs[filepath.Dir(f)] = true
	}
	for d := range dirs {
		if d != filepath.Clean(s.LogsDir) && s.within(d) {
			_ = os.Remove(d) // fails harmlessly unless empty
		}
	}
}

func (s *Sweeper) within(path string) bool {
	rel, err := filepath.Rel(filepath.Clean(s.LogsDir), filepath.Clean(path))
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func (s *Sweeper) logger() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}
