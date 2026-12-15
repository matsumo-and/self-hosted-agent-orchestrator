package github

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestParsePRURL(t *testing.T) {
	out := "Creating draft pull request for x into main\n\nhttps://github.com/o/r/pull/12\n"
	if got := ParsePRURL(out); got != "https://github.com/o/r/pull/12" {
		t.Fatalf("got %q", got)
	}
	if got := ParsePRURL("error: nope"); got != "" {
		t.Fatalf("got %q", got)
	}
}

func run(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
}

func TestFindOpenPR(t *testing.T) {
	dir := t.TempDir()
	origin := filepath.Join(dir, "origin.git")
	repo := filepath.Join(dir, "repo")
	run(t, dir, "init", "-q", "--bare", origin)
	run(t, dir, "init", "-q", repo)
	run(t, repo, "remote", "add", "origin", origin)
	gh, _ := filepath.Abs("testdata/fake-gh.sh")
	c := CLI{Path: gh, Env: os.Environ()}

	if url, err := c.FindOpenPR(context.Background(), repo, "", "feat/x"); err != nil || url != "" {
		t.Fatalf("none: %q %v", url, err)
	}
	_ = os.MkdirAll(filepath.Join(origin, "fake-prs"), 0o755)
	_ = os.WriteFile(filepath.Join(origin, "fake-prs", "feat_x"), []byte("https://github.com/o/r/pull/3\n"), 0o600)
	if url, err := c.FindOpenPR(context.Background(), repo, "", "feat/x"); err != nil || url != "https://github.com/o/r/pull/3" {
		t.Fatalf("existing: %q %v", url, err)
	}
	_ = os.WriteFile(filepath.Join(origin, "fake-gh-mode"), []byte("listfail"), 0o600)
	if _, err := c.FindOpenPR(context.Background(), repo, "", "feat/x"); err == nil || !strings.Contains(err.Error(), "Bad credentials") {
		t.Fatalf("failure: %v", err)
	}
}

func TestCreateArgs(t *testing.T) {
	got := strings.Join(CreateArgs("github.com/o/r", "main", "feat/x", "--title-like", "/tmp/b.md"), " ")
	if got != "pr create --repo=github.com/o/r --draft --base=main --head=feat/x --title=--title-like --body-file=/tmp/b.md" {
		t.Fatalf("%s", got)
	}
}

func TestRepoFromRemote(t *testing.T) {
	for in, want := range map[string]string{
		"git@github.com:o/r.git":             "github.com/o/r",
		"https://github.com/o/r":             "github.com/o/r",
		"https://github.com/o/r.git":         "github.com/o/r",
		"https://x-token@github.com/o/r.git": "github.com/o/r",
		"ssh://git@ghe.example.com:22/o/r":   "ghe.example.com/o/r",
		"/tmp/origin.git":                    "",
		"file:///tmp/origin.git":             "",
		"https://github.com/o":               "",
	} {
		if got := RepoFromRemote(in); got != want {
			t.Errorf("%s: %q, want %q", in, got, want)
		}
	}
}
