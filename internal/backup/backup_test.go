package backup

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/store"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/task"
)

func TestSnapshotsAndPrune(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dir, "db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.CreateRepository(ctx, &task.Repository{Name: "r", LocalPath: "/x", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 15, 3, 0, 0, 0, time.UTC)
	r := &Runner{Store: st, Dir: filepath.Join(dir, "backups"), Keep: 2, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now: func() time.Time { return now }}

	first, err := r.MaybeBackup(ctx)
	if err != nil || first == "" {
		t.Fatalf("first: %q %v", first, err)
	}
	if fi, _ := os.Stat(first); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %o", fi.Mode().Perm())
	}
	// The snapshot is a usable database with the data.
	db, err := sql.Open("sqlite", "file:"+first+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM repositories`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("snapshot rows %d %v", n, err)
	}
	_ = db.Close()

	now = now.Add(time.Hour)
	if p, _ := r.MaybeBackup(ctx); p != "" {
		t.Fatal("a snapshot younger than a day must not be repeated")
	}
	for range 3 {
		now = now.Add(Every)
		if p, err := r.MaybeBackup(ctx); err != nil || p == "" {
			t.Fatalf("due snapshot: %q %v", p, err)
		}
	}
	snaps, _ := r.list()
	if len(snaps) != 2 || snaps[1].at != now.Truncate(time.Second) {
		t.Fatalf("kept %v", snaps)
	}
	if _, err := os.Stat(first); !os.IsNotExist(err) {
		t.Fatal("oldest snapshot not pruned")
	}
}

func TestDisabled(t *testing.T) {
	r := &Runner{Dir: filepath.Join(t.TempDir(), "b"), Keep: 0}
	if p, err := r.MaybeBackup(context.Background()); p != "" || err != nil {
		t.Fatalf("%q %v", p, err)
	}
}
