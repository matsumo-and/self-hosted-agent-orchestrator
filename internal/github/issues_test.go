package github

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestListIssues(t *testing.T) {
	dir := t.TempDir()
	issues := filepath.Join(dir, "issues.json")
	args := filepath.Join(dir, "args")
	_ = os.WriteFile(issues, []byte(`[
	  {"number":1,"title":"a","body":"b","html_url":"u1","author_association":"OWNER","user":{"login":"me"}},
	  {"number":2,"title":"pr","body":"","html_url":"u2","author_association":"OWNER","pull_request":{"url":"x"}},
	  {"number":3,"title":"c","body":null,"html_url":"u3","author_association":"NONE"}]`), 0o600)
	bin, _ := filepath.Abs("testdata/fake-gh-api.sh")
	c := CLI{Path: bin, Env: []string{"FAKE_ISSUES=" + issues, "FAKE_ARGS=" + args, "PATH=" + os.Getenv("PATH")}}
	got, err := c.ListIssues(context.Background(), "github.example.com/o/r", "agent task")
	if err != nil || len(got) != 2 || got[0].Number != 1 || got[1].Number != 3 {
		t.Fatalf("%+v %v", got, err)
	}
	if !got[0].Trusted() || got[1].Trusted() || got[0].User.Login != "me" {
		t.Fatalf("%+v", got)
	}
	a, _ := os.ReadFile(args)
	for _, want := range []string{"--hostname\ngithub.example.com", "repos/o/r/issues", "labels=agent task", "state=open"} {
		if !strings.Contains(string(a), want) {
			t.Errorf("args %q lack %q", a, want)
		}
	}
	if _, err := c.ListIssues(context.Background(), "o/r", "x"); err == nil {
		t.Fatal("repo without host must be refused")
	}
	c.Env = append(c.Env, "FAKE_FAIL=1")
	if _, err := c.ListIssues(context.Background(), "github.com/o/r", "x"); err == nil || !strings.Contains(err.Error(), "HTTP 404") {
		t.Fatalf("err %v", err)
	}
}
