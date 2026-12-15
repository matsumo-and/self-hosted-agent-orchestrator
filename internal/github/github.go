// Package github wraps the gh CLI for the few operations the orchestrator
// performs itself: finding and creating draft pull requests. Authentication is
// gh's own (its keyring or GH_TOKEN in the environment); nothing is stored.
package github

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

// EnvAllow lists the variables gh needs on top of a minimal environment:
// its config and token variables, and proxies.
var EnvAllow = []string{
	"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN", "GH_HOST", "GH_CONFIG_DIR",
	"XDG_CONFIG_HOME", "HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "https_proxy", "http_proxy", "no_proxy",
}

// lookupTimeout bounds a PR lookup.
const lookupTimeout = 60 * time.Second

// CLI runs gh.
type CLI struct {
	Path string // gh binary; "gh" when empty
	Env  []string
}

// Bin returns the gh binary to run.
func (c CLI) Bin() string {
	if c.Path == "" {
		return "gh"
	}
	return c.Path
}

// remotePattern matches scp-like (git@host:owner/repo) and URL remotes.
var remotePattern = regexp.MustCompile(`^(?:(?:https|ssh|git)://(?:[^@/]+@)?([^/:]+)(?::[0-9]+)?/|[^@/]+@([^:/]+):)([A-Za-z0-9_.-]+)/([A-Za-z0-9_.-]+?)(?:\.git)?/?$`)

// RepoFromRemote returns the gh --repo value (HOST/OWNER/REPO) for a remote
// URL, or "" when the remote is not a hosted repository (e.g. a local path).
func RepoFromRemote(remote string) string {
	m := remotePattern.FindStringSubmatch(strings.TrimSpace(remote))
	if m == nil {
		return ""
	}
	host := m[1]
	if host == "" {
		host = m[2]
	}
	return host + "/" + m[3] + "/" + m[4]
}

func repoArgs(repo string) []string {
	if repo == "" {
		return nil
	}
	return []string{"--repo=" + repo}
}

// FindOpenPR returns the URL of an open pull request whose head is branch in
// repo (HOST/OWNER/REPO; "" lets gh infer it from dir), or "" when there is none.
func (c CLI) FindOpenPR(ctx context.Context, dir, repo, branch string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	args := append([]string{"pr", "list"}, repoArgs(repo)...)
	args = append(args, "--head="+branch, "--state", "open", "--json", "url", "--jq", ".[0].url // \"\"", "--limit", "1")
	cmd := exec.CommandContext(ctx, c.Bin(), args...)
	cmd.Dir, cmd.Env = dir, c.Env
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && msg != "" {
			return "", fmt.Errorf("gh pr list: %s", firstLine(msg))
		}
		return "", fmt.Errorf("gh pr list: %w", err)
	}
	url := strings.TrimSpace(stdout.String())
	if url != "" && !prURL.MatchString(url) {
		return "", fmt.Errorf("gh pr list: unexpected output %q", firstLine(url))
	}
	return url, nil
}

// CreateArgs are the arguments of `gh` that open a draft pull request.
// Values use the --flag=value form so one starting with "-" stays a value.
func CreateArgs(repo, base, head, title, bodyFile string) []string {
	args := append([]string{"pr", "create"}, repoArgs(repo)...)
	return append(args, "--draft", "--base="+base, "--head="+head, "--title="+title, "--body-file="+bodyFile)
}

var prURL = regexp.MustCompile(`https://[^\s]+/pull/[0-9]+`)

// ParsePRURL returns the last pull request URL in out, or "".
func ParsePRURL(out string) string {
	all := prURL.FindAllString(out, -1)
	if len(all) == 0 {
		return ""
	}
	return all[len(all)-1]
}

func firstLine(s string) string {
	l, _, _ := strings.Cut(s, "\n")
	return l
}
