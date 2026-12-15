package store

import (
	"context"
	"fmt"
	"os"
)

// Backup writes a consistent copy of the database to dest with VACUUM INTO.
// dest must not exist. The copy is readable by the owner only.
func (s *Store) Backup(ctx context.Context, dest string) error {
	tmp := dest + ".tmp"
	_ = os.Remove(tmp) // a leftover from an interrupted backup
	if _, err := s.w.ExecContext(ctx, `VACUUM INTO ?`, tmp); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("vacuum into: %w", err)
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dest)
}
