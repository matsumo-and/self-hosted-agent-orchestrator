// Package gitwt creates one git worktree (and branch) per task attempt, confined
// to a single root directory.
package gitwt

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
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

	remote := hasRemote(ctx, repo, "origin")
	if remote {
		// Best effort and bounded: an offline or hanging fetch must not block
		// local work, and it runs outside the repo lock so it cannot stall
		// other tasks for the same repository.
		fctx, cancel := context.WithTimeout(ctx, fetchTimeout)
		_, _ = git(fctx, repo, "fetch", "--quiet", "origin", base)
		cancel()
	}

	l := m.repoLock(repo)
	l.Lock()
	defer l.Unlock()

	start := base
	if remote {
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
	// Reject linked worktrees (including the orchestrator's own task worktrees):
	// only a main working tree can be registered.
	out, err = git(ctx, abs, "rev-parse", "--git-dir", "--git-common-dir")
	if err != nil {
		return "", err
	}
	if dirs := strings.Fields(out); len(dirs) != 2 || dirs[0] != dirs[1] {
		return "", fmt.Errorf("%s is a linked worktree; register the main repository", path)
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

// fetchTimeout bounds the best-effort fetch before creating a worktree.
const fetchTimeout = 60 * time.Second

// gitEnv drops the orchestrator's own settings (including its API token) so
// repository hooks never see them, and makes git fail instead of prompting.
func gitEnv(env []string) []string {
	out := make([]string, 0, len(env)+3)
	hasSSH := false
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "ORCH_") {
			continue
		}
		if k == "GIT_SSH_COMMAND" {
			hasSSH = true
		}
		out = append(out, kv)
	}
	out = append(out, "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	if !hasSSH {
		// GIT_TERMINAL_PROMPT only covers HTTPS; keep ssh from asking on a tty.
		out = append(out, "GIT_SSH_COMMAND=ssh -o BatchMode=yes")
	}
	return out
}

func git(ctx context.Context, dir string, args ...string) (string, error) {
	// Never run a repository-configured fsmonitor command from the orchestrator.
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.fsmonitor=false"}, args...)...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = gitEnv(os.Environ())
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

// Changes lists uncommitted changes (including untracked files) in a worktree,
// one porcelain line per path. Empty means the worktree is clean.
func Changes(ctx context.Context, dir string) ([]string, error) {
	out, err := git(ctx, dir, "status", "--porcelain", "--untracked-files=all")
	if err != nil {
		return nil, err
	}
	var lines []string
	for _, l := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if l != "" {
			lines = append(lines, l)
		}
	}
	return lines, nil
}

// Head returns the commit id HEAD points to in dir.
func Head(ctx context.Context, dir string) (string, error) {
	out, err := git(ctx, dir, "rev-parse", "HEAD")
	return strings.TrimSpace(out), err
}

// Ahead counts the commits on HEAD in dir that are not on base (origin/base
// when the remote has it, otherwise the local branch).
func Ahead(ctx context.Context, dir, base string) (int, error) {
	if err := checkRefName(ctx, base); err != nil {
		return 0, err
	}
	ref := base
	if _, err := git(ctx, dir, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+base); err == nil {
		ref = "origin/" + base
	}
	out, err := git(ctx, dir, "rev-list", "--count", ref+"..HEAD")
	if err != nil {
		return 0, err
	}
	var n int
	_, err = fmt.Sscanf(strings.TrimSpace(out), "%d", &n)
	return n, err
}

// MaxDiff is the most Diff returns.
const MaxDiff = 512 << 10

// Diff returns the changes of HEAD against base (as "git diff base...HEAD":
// stat, then patch), cut at MaxDiff bytes. Repository-defined diff drivers
// and textconv filters are not run.
func Diff(ctx context.Context, dir, base string) (out string, truncated bool, err error) {
	if err := checkRefName(ctx, base); err != nil {
		return "", false, err
	}
	ref := base
	if _, err := git(ctx, dir, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+base); err == nil {
		ref = "origin/" + base
	}
	// --text: a .gitattributes "binary"/"-diff" committed by the agent must
	// not hide changes from the reviewer.
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-c", "core.fsmonitor=false", "diff", "--no-ext-diff", "--no-textconv", "--text",
		"--no-color", "--stat", "--patch", ref+"...HEAD", "--")
	cmd.Dir = dir
	cmd.Env = gitEnv(os.Environ())
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", false, err
	}
	if err := cmd.Start(); err != nil {
		return "", false, err
	}
	// Read at most MaxDiff+1 bytes; stop git rather than buffer a huge diff.
	buf, rerr := io.ReadAll(io.LimitReader(stdout, MaxDiff+1))
	truncated = len(buf) > MaxDiff
	if truncated {
		_ = cmd.Process.Kill()
	}
	werr := cmd.Wait()
	switch {
	case rerr != nil:
		return "", false, rerr
	case !truncated && werr != nil:
		return "", false, fmt.Errorf("git diff: %w", werr)
	}
	if truncated {
		cut := MaxDiff
		for cut > 0 && !utf8.RuneStart(buf[cut]) {
			cut--
		}
		buf = buf[:cut]
	}
	return string(buf), truncated, nil
}

// ConfigValue returns a git config value as seen from dir, or "".
func ConfigValue(ctx context.Context, dir, key string) string {
	out, err := git(ctx, dir, "config", "--get", key)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// ErrDirty is returned by Remove when the worktree has uncommitted changes.
var ErrDirty = errors.New("worktree has uncommitted changes")

// Remove deletes a worktree created by Create. It refuses when the worktree
// has uncommitted or untracked changes; the branch and its commits stay in the
// repository.
func (m *Manager) Remove(ctx context.Context, repo, path string) error {
	if err := m.within(path); err != nil {
		return err
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		l := m.repoLock(repo)
		l.Lock()
		defer l.Unlock()
		_, err := git(ctx, repo, "worktree", "prune")
		return err
	}
	changes, err := Changes(ctx, path)
	if err != nil {
		return err
	}
	if len(changes) > 0 {
		return fmt.Errorf("%w (%d paths)", ErrDirty, len(changes))
	}
	l := m.repoLock(repo)
	l.Lock()
	defer l.Unlock()
	_, err = git(ctx, repo, "worktree", "remove", path)
	return err
}

// Env is the environment for git commands that talk to a remote: the
// orchestrator's own settings are dropped and git never prompts.
func Env(env []string) []string { return gitEnv(env) }

// VerifyWorktree checks that the worktree at path still belongs to the main
// repository at repo. A linked worktree's .git is a plain file inside the
// worktree, so whoever can write there (the agent) could point it at a git
// directory with its own config (credential helpers, fsmonitor, remote
// rewrites). Run this before the orchestrator's own git commands.
func VerifyWorktree(ctx context.Context, repo, path string) error {
	want, err := filepath.EvalSymlinks(filepath.Join(repo, ".git"))
	if err != nil {
		return fmt.Errorf("resolve %s/.git: %w", repo, err)
	}
	out, err := git(ctx, path, "rev-parse", "--path-format=absolute", "--git-common-dir", "--absolute-git-dir")
	if err != nil {
		return err
	}
	dirs := strings.Split(strings.TrimSpace(out), "\n")
	if len(dirs) != 2 {
		return fmt.Errorf("unexpected rev-parse output for %s", path)
	}
	common, err1 := filepath.EvalSymlinks(dirs[0])
	gitDir, err2 := filepath.EvalSymlinks(dirs[1])
	if err := errors.Join(err1, err2); err != nil {
		return err
	}
	if common != want || filepath.Dir(gitDir) != filepath.Join(want, "worktrees") {
		return fmt.Errorf("worktree %s no longer points into %s (git dir %s)", path, want, gitDir)
	}
	return nil
}

// PushURL is the URL `git push origin` would use from dir, after any
// insteadOf rewrites in the effective config.
func PushURL(ctx context.Context, dir string) (string, error) {
	out, err := git(ctx, dir, "remote", "get-url", "--push", "origin")
	return strings.TrimSpace(out), err
}
