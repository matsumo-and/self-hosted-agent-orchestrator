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

// Trusted reports whether the issue was opened by someone with write access
// to the repository. A label alone proves nothing: issue forms can apply
// labels for anyone.
func (i Issue) Trusted() bool {
	switch i.AuthorAssociation {
	case "OWNER", "MEMBER", "COLLABORATOR":
		return true
	}
	return false
}

// MaxIssues is how many issues ListIssues returns at most.
const MaxIssues = 30

// ListIssues returns the open issues (not pull requests) of repo
// (HOST/OWNER/REPO) that carry label, oldest first.
func (c CLI) ListIssues(ctx context.Context, repo, label string) ([]Issue, error) {
	host, path, ok := strings.Cut(repo, "/")
	if !ok || host == "" || strings.Count(path, "/") != 1 {
		return nil, fmt.Errorf("not a hosted repository: %q", repo)
	}
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.Bin(), "api", "--hostname", host, "-X", "GET", "repos/"+path+"/issues",
		"-f", "labels="+label, "-f", "state=open", "-f", "sort=created", "-f", "direction=asc",
		"-f", fmt.Sprintf("per_page=%d", MaxIssues))
	cmd.Env = c.Env
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && msg != "" {
			return nil, fmt.Errorf("gh api issues: %s", firstLine(msg))
		}
		return nil, fmt.Errorf("gh api issues: %w", err)
	}
	var all []Issue
	if err := json.Unmarshal(stdout.Bytes(), &all); err != nil {
		return nil, fmt.Errorf("gh api issues: %w", err)
	}
	out := all[:0]
	for _, i := range all {
		if i.PullRequest == nil {
			out = append(out, i)
		}
	}
	return out, nil
}
