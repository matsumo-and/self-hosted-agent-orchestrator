package github

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fakeAPI(t *testing.T) (CLI, string) {
	t.Helper()
	dir := t.TempDir()
	bin, _ := filepath.Abs("testdata/fake-gh-api.sh")
	return CLI{Path: bin, Env: []string{"FAKE_DIR=" + dir, "PATH=" + os.Getenv("PATH")}}, dir
}

func TestListIssues(t *testing.T) {
	c, dir := fakeAPI(t)
	_ = os.WriteFile(filepath.Join(dir, "page-1"), []byte(`[
	  {"number":1,"title":"a","body":"b","html_url":"u1","author_association":"OWNER","user":{"login":"me"}},
	  {"number":2,"title":"pr","body":"","html_url":"u2","author_association":"OWNER","pull_request":{"url":"x"}},
	  {"number":3,"title":"c","body":null,"html_url":"u3","author_association":"NONE"}]`), 0o600)
	got, err := c.ListIssues(context.Background(), "github.example.com/o/r", "agent task")
	if err != nil || len(got) != 2 || got[0].Number != 1 || got[1].Number != 3 {
		t.Fatalf("%+v %v", got, err)
	}
	if !got[0].MaybeTrusted() || got[1].MaybeTrusted() || got[0].User.Login != "me" {
		t.Fatalf("%+v", got)
	}
	a, _ := os.ReadFile(filepath.Join(dir, "args"))
	for _, want := range []string{"--hostname\ngithub.example.com", "repos/o/r/issues", "labels=agent task", "state=open", "page=1"} {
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

func TestListIssuesPagesAndCap(t *testing.T) {
	c, dir := fakeAPI(t)
	page := func(n, from int) {
		var items []string
		for i := range n {
			items = append(items, fmt.Sprintf(`{"number":%d,"author_association":"OWNER"}`, from+i))
		}
		_ = os.WriteFile(filepath.Join(dir, fmt.Sprintf("page-%d", from/100+1)), []byte("["+strings.Join(items, ",")+"]"), 0o600)
	}
	page(100, 0)
	page(5, 100)
	got, err := c.ListIssues(context.Background(), "github.com/o/r", "x")
	if err != nil || len(got) != 105 {
		t.Fatalf("%d %v", len(got), err)
	}
	page(100, 100)
	page(100, 200)
	got, err = c.ListIssues(context.Background(), "github.com/o/r", "x")
	if !errors.Is(err, ErrTooManyIssues) || len(got) != 300 {
		t.Fatalf("%d %v", len(got), err)
	}
}

func TestCanWrite(t *testing.T) {
	c, dir := fakeAPI(t)
	for login, perm := range map[string]string{"admin1": "admin", "writer": "write", "reader": "read", "nobody": "none"} {
		_ = os.WriteFile(filepath.Join(dir, "perm-"+login), []byte(`{"permission":"`+perm+`"}`), 0o600)
	}
	for login, want := range map[string]bool{"admin1": true, "writer": true, "reader": false, "nobody": false, "a/b": false, "": false} {
		if got, err := c.CanWrite(context.Background(), "github.com/o/r", login); got != want || err != nil {
			t.Errorf("%q: %v %v", login, got, err)
		}
	}
}
