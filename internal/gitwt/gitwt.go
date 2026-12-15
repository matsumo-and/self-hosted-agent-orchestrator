// Package gitwt creates one git worktree (and branch) per task attempt, confined
// to a single root directory.
package gitwt

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

// Manager creates worktrees under Root.
type Manager struct {
	Root string

	mu    sync.Mutex
	locks map[string]*sync.Mutex // per repository: serializes .git metadata changes
}

// New returns a Manager rooted at root (created if missing).
func New(root string) (*Manager, error) {
	if err := os.MkdirAll(root, 0o750); err != nil {
		return nil, err
	}
	abs, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, err
	}
	return &Manager{Root: abs, locks: map[string]*sync.Mutex{}}, nil
}

func (m *Manager) repoLock(repo string) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	l, ok := m.locks[repo]
	if !ok {
		l = &sync.Mutex{}
		m.locks[repo] = l
	}
	return l
}

// Worktree is a created workspace.
type Worktree struct {
	Path       string
	Branch     string
	StartPoint string
}

var safeSegment = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// Create makes a new branch at the tip of base (origin/base when the remote has
// it, otherwise the local branch) and checks it out into Root/name.
func (m *Manager) Create(ctx context.Context, repo, name, branch, base string) (*Worktree, error) {
	if !safeSegment.MatchString(name) {
		return nil, fmt.Errorf("invalid worktree name %q", name)
	}
	path := filepath.Join(m.Root, name)
	if err := m.within(path); err != nil {
		return nil, err
	}
	if err := checkRefName(ctx, branch); err != nil {
		return nil, err
	}
	if err := checkRefName(ctx, base); err != nil {
		return nil, err
	}
	if _, err := os.Stat(path); err == nil {
		return nil, fmt.Errorf("worktree path already exists: %s", path)
	}

	l := m.repoLock(repo)
	l.Lock()
	defer l.Unlock()

	start := base
	if hasRemote(ctx, repo, "origin") {
		// Best effort: an offline fetch should not block local work.
		_, _ = git(ctx, repo, "fetch", "--quiet", "origin", base)
		if _, err := git(ctx, repo, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+base); err == nil {
			start = "origin/" + base
		}
	}
	if _, err := git(ctx, repo, "rev-parse", "--verify", "--quiet", start+"^{commit}"); err != nil {
		return nil, fmt.Errorf("base branch %q not found in %s", base, repo)
	}
	if _, err := git(ctx, repo, "worktree", "add", "--no-track", "-b", branch, path, start); err != nil {
		return nil, err
	}
	return &Worktree{Path: path, Branch: branch, StartPoint: start}, nil
}

func (m *Manager) within(path string) error {
	rel, err := filepath.Rel(m.Root, filepath.Clean(path))
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
		return fmt.Errorf("path %s escapes worktree root", path)
	}
	return nil
}

// RepoRoot returns the top-level directory of the repository at path, with
// symlinks resolved. It errors if path is not the root of a git work tree.
func RepoRoot(ctx context.Context, path string) (string, error) {
	abs, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	out, err := git(ctx, abs, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", fmt.Errorf("%s is not a git repository", path)
	}
	top, err := filepath.EvalSymlinks(strings.TrimSpace(out))
	if err != nil {
		return "", err
	}
	if top != abs {
		return "", fmt.Errorf("%s is inside repository %s; register the repository root", path, top)
	}
	return top, nil
}

// RemoteURL returns the origin URL or "".
func RemoteURL(ctx context.Context, repo string) string {
	out, err := git(ctx, repo, "remote", "get-url", "origin")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

func hasRemote(ctx context.Context, repo, name string) bool {
	_, err := git(ctx, repo, "remote", "get-url", name)
	return err == nil
}

func checkRefName(ctx context.Context, branch string) error {
	if branch == "" || strings.HasPrefix(branch, "-") {
		return fmt.Errorf("invalid branch name %q", branch)
	}
	if _, err := git(ctx, "", "check-ref-format", "--branch", branch); err != nil {
		return fmt.Errorf("invalid branch name %q", branch)
	}
	return nil
}

// Slug makes a short branch-safe fragment from free text (ASCII only).
func Slug(s string, maxLen int) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			dash = false
		case !dash && b.Len() > 0:
			b.WriteByte('-')
			dash = true
		}
		if b.Len() >= maxLen {
			break
		}
	}
	return strings.Trim(b.String(), "-")
}

func git(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	// Never prompt for credentials; fail instead.
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && msg != "" {
			return "", fmt.Errorf("git %s: %s", args[0], msg)
		}
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	return stdout.String(), nil
}
