package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

// Issue is an open issue as the REST API reports it.
type Issue struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	Body   string `json:"body"`
	URL    string `json:"html_url"`
	// AuthorAssociation is the author's relation to the repository
	// (OWNER, MEMBER, COLLABORATOR, CONTRIBUTOR, NONE, ...).
	AuthorAssociation string `json:"author_association"`
	User              struct {
		Login string `json:"login"`
	} `json:"user"`
	// PullRequest is set when the "issue" is a pull request.
	PullRequest *json.RawMessage `json:"pull_request,omitempty"`
}

// MaybeTrusted reports whether the author's association could come with
// write access. It is a cheap pre-filter only: MEMBER and COLLABORATOR also
// cover read-only members; confirm with CanWrite.
func (i Issue) MaybeTrusted() bool {
	switch i.AuthorAssociation {
	case "OWNER", "MEMBER", "COLLABORATOR":
		return true
	}
	return false
}

// issuePages × 100 is how many issues ListIssues reads at most.
const issuePages = 3

// ErrTooManyIssues accompanies a partial list when more issues match than
// ListIssues reads.
var ErrTooManyIssues = errors.New("more open issues carry the label than are read")

// ListIssues returns the open issues (not pull requests) of repo
// (HOST/OWNER/REPO) that carry label, oldest first. When more match than it
// reads, it returns what it read with ErrTooManyIssues.
func (c CLI) ListIssues(ctx context.Context, repo, label string) ([]Issue, error) {
	host, path, err := splitRepo(repo)
	if err != nil {
		return nil, err
	}
	var out []Issue
	for page := 1; page <= issuePages; page++ {
		var batch []Issue
		if err := c.api(ctx, host, &batch, "repos/"+path+"/issues", "labels="+label, "state=open", "sort=created",
			"direction=asc", "per_page=100", fmt.Sprintf("page=%d", page)); err != nil {
			return nil, fmt.Errorf("gh api issues: %w", err)
		}
		for _, i := range batch {
			if i.PullRequest == nil {
				out = append(out, i)
			}
		}
		if len(batch) < 100 {
			return out, nil
		}
	}
	return out, ErrTooManyIssues
}

// CanWrite reports whether login has write, maintain or admin permission on
// repo (HOST/OWNER/REPO).
func (c CLI) CanWrite(ctx context.Context, repo, login string) (bool, error) {
	host, path, err := splitRepo(repo)
	if err != nil {
		return false, err
	}
	if login == "" || strings.ContainsAny(login, "/?#%") {
		return false, nil
	}
	var p struct {
		Permission string `json:"permission"` // admin, write, read or none ("maintain" reports "write")
	}
	if err := c.api(ctx, host, &p, "repos/"+path+"/collaborators/"+login+"/permission"); err != nil {
		return false, fmt.Errorf("gh api permission: %w", err)
	}
	return p.Permission == "admin" || p.Permission == "write", nil
}

func splitRepo(repo string) (host, path string, err error) {
	host, path, ok := strings.Cut(repo, "/")
	if !ok || host == "" || strings.Count(path, "/") != 1 {
		return "", "", fmt.Errorf("not a hosted repository: %q", repo)
	}
	return host, path, nil
}

// api runs `gh api --hostname host -X GET endpoint -f field...` and decodes
// its JSON output into v.
func (c CLI) api(ctx context.Context, host string, v any, endpoint string, fields ...string) error {
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	args := []string{"api", "--hostname", host, "-X", "GET", endpoint}
	for _, f := range fields {
		args = append(args, "-f", f)
	}
	cmd := exec.CommandContext(ctx, c.Bin(), args...)
	cmd.Env = c.Env
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && msg != "" {
			return errors.New(firstLine(msg))
		}
		return err
	}
	return json.Unmarshal(stdout.Bytes(), v)
}
