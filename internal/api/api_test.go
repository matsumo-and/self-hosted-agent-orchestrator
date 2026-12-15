package api

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/events"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/gitwt"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/store"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/task"
)

const token = "test-token-0123456789"

type fakeWorkers struct {
	st  *store.Store
	max int
}

func (f *fakeWorkers) Cancel(ctx context.Context, id, actor string) (*task.Task, error) {
	t, err := f.st.GetTask(ctx, id)
	if err != nil {
		return nil, err
	}
	return f.st.TransitionTask(ctx, id, store.Transition{From: t.State, To: task.Cancelled, Actor: actor})
}
func (f *fakeWorkers) CleanupWorktree(ctx context.Context, id string) (*task.Task, error) {
	t, err := f.st.GetTask(ctx, id)
	if err != nil {
		return nil, err
	}
	if !t.State.Terminal() {
		return nil, task.ErrNotFinished
	}
	if t.Title == "dirty" {
		return nil, gitwt.ErrDirty
	}
	if err := f.st.SetWorktreeRemoved(ctx, id, t.Attempt); err != nil {
		return nil, err
	}
	return f.st.GetTask(ctx, id)
}
func (f *fakeWorkers) HasRuntime(n string) bool { return n == "claude-code" }
func (f *fakeWorkers) RuntimeNames() []string   { return []string{"claude-code"} }
func (f *fakeWorkers) Running() int             { return 0 }
func (f *fakeWorkers) MaxWorkers() int          { return f.max }
func (f *fakeWorkers) SetMaxWorkers(n int)      { f.max = n }
func (f *fakeWorkers) Decide(ctx context.Context, id string, approve bool, sha, comment, actor string) (*task.Task, error) {
	t, err := f.st.GetTask(ctx, id)
	if err != nil {
		return nil, err
	}
	if t.State != task.WaitingApproval {
		return nil, &task.ErrInvalidTransition{From: t.State, To: task.CreatingPR}
	}
	if t.Title == "gone" {
		return nil, task.ErrNoWorktree
	}
	if approve && sha != t.CommitSHA {
		return nil, task.ErrStaleReview
	}
	tr := store.Transition{From: t.State, To: task.CreatingPR, Actor: actor, Decision: &store.Decision{Kind: store.DecisionApproved, Comment: comment}}
	if !approve {
		tr.To, tr.ErrorCode, tr.Decision.Kind = task.Failed, task.ErrRejected, store.DecisionRejected
	}
	return f.st.TransitionTask(ctx, id, tr)
}

type testEnv struct {
	srv   *httptest.Server
	st    *store.Store
	root  string
	wakes int
}

func setup(t *testing.T) *testEnv {
	t.Helper()
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	bus := events.NewBus()
	st, err := store.Open(context.Background(), filepath.Join(dir, "db"), bus)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	e := &testEnv{st: st, root: filepath.Join(dir, "src")}
	_ = os.Mkdir(e.root, 0o755)
	h := New(Options{
		Store: st, Bus: bus, Workers: &fakeWorkers{st: st, max: 1}, MaxWorkersLimit: 4, Wake: func() { e.wakes++ },
		Token: token, AllowedRoots: []string{e.root}, AllowedOrigins: []string{"http://localhost:3000"},
		TailscaleUsers: []string{"Alice@example.com"},
		Defaults:       Defaults{Runtime: "claude-code", Timeout: time.Hour, BudgetUSD: 5, MaxIterations: 3, Research: true},
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	e.srv = httptest.NewServer(h)
	t.Cleanup(e.srv.Close)
	return e
}

func (e *testEnv) do(t *testing.T, method, path, body string, hdr map[string]string) (*http.Response, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(method, e.srv.URL+path, strings.NewReader(body))
	if _, ok := hdr["Authorization"]; !ok && hdr["Cookie"] == "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range hdr {
		if v != "" {
			req.Header.Set(k, v)
		}
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp, out
}

func (e *testEnv) repo(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(e.root, "proj")
	_ = os.Mkdir(dir, 0o755)
	cmd := exec.Command("git", "init", "-q", "-b", "main")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	resp, body := e.do(t, "POST", "/api/repositories", `{"local_path":"`+dir+`"}`, nil)
	if resp.StatusCode != 201 {
		t.Fatalf("create repo %d %v", resp.StatusCode, body)
	}
	return body["id"].(string)
}

func TestAuth(t *testing.T) {
	e := setup(t)
	if resp, _ := e.do(t, "GET", "/api/healthz", "", map[string]string{"Authorization": ""}); resp.StatusCode != 200 {
		t.Fatal("healthz must be public")
	}
	if resp, _ := e.do(t, "GET", "/api/tasks", "", map[string]string{"Authorization": "Bearer wrong"}); resp.StatusCode != 401 {
		t.Fatalf("bad token: %d", resp.StatusCode)
	}

	// login requires an allowed origin
	if resp, _ := e.do(t, "POST", "/api/session", `{"token":"`+token+`"}`, map[string]string{"Authorization": "", "Origin": "https://evil.example"}); resp.StatusCode != 403 {
		t.Fatalf("evil origin login: %d", resp.StatusCode)
	}
	resp, _ := e.do(t, "POST", "/api/session", `{"token":"`+token+`"}`, map[string]string{"Authorization": "", "Origin": "http://localhost:3000"})
	if resp.StatusCode != 200 {
		t.Fatalf("login %d", resp.StatusCode)
	}
	var cookie *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == sessionCookie {
			cookie = c
		}
	}
	if cookie == nil || !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("cookie %+v", cookie)
	}
	ck := cookie.Name + "=" + cookie.Value
	if resp, _ := e.do(t, "GET", "/api/tasks", "", map[string]string{"Cookie": ck}); resp.StatusCode != 200 {
		t.Fatalf("cookie GET %d", resp.StatusCode)
	}
	// CSRF: cookie-authenticated POST needs an allowed Origin
	if resp, _ := e.do(t, "POST", "/api/tasks", `{}`, map[string]string{"Cookie": ck}); resp.StatusCode != 403 {
		t.Fatalf("no origin POST %d", resp.StatusCode)
	}
	if resp, _ := e.do(t, "POST", "/api/tasks", `{}`, map[string]string{"Cookie": ck, "Origin": "https://evil.example"}); resp.StatusCode != 403 {
		t.Fatalf("evil origin POST %d", resp.StatusCode)
	}
	if resp, _ := e.do(t, "POST", "/api/tasks", `{}`, map[string]string{"Cookie": ck, "Origin": "http://localhost:3000"}); resp.StatusCode != 400 {
		t.Fatalf("allowed origin POST should reach validation: %d", resp.StatusCode)
	}
	// tampered cookie
	if resp, _ := e.do(t, "GET", "/api/tasks", "", map[string]string{"Cookie": sessionCookie + "=9999999999.deadbeef"}); resp.StatusCode != 401 {
		t.Fatalf("forged cookie %d", resp.StatusCode)
	}
}

func TestRepositoryValidation(t *testing.T) {
	e := setup(t)
	outside := t.TempDir()
	cmd := exec.Command("git", "init", "-q")
	cmd.Dir = outside
	_ = cmd.Run()
	if resp, _ := e.do(t, "POST", "/api/repositories", `{"local_path":"`+outside+`"}`, nil); resp.StatusCode != 400 {
		t.Fatalf("outside allowed root: %d", resp.StatusCode)
	}
	if resp, _ := e.do(t, "POST", "/api/repositories", `{"local_path":"relative"}`, nil); resp.StatusCode != 400 {
		t.Fatalf("relative: %d", resp.StatusCode)
	}
	id := e.repo(t)
	resp, body := e.do(t, "PATCH", "/api/repositories/"+id, `{"verify_command":"make test","default_branch":"-x"}`, nil)
	if resp.StatusCode != 400 {
		t.Fatalf("bad branch: %d %v", resp.StatusCode, body)
	}
	resp, body = e.do(t, "PATCH", "/api/repositories/"+id, `{"verify_command":"make test"}`, nil)
	if resp.StatusCode != 200 || body["verify_command"] != "make test" || body["name"] != "proj" {
		t.Fatalf("patch: %d %v", resp.StatusCode, body)
	}
}

func TestTaskLifecycle(t *testing.T) {
	e := setup(t)
	repoID := e.repo(t)

	for _, bad := range []string{
		`{"title":"","instruction":"x","repository_id":"` + repoID + `"}`,
		`{"title":"t","instruction":"x","repository_id":"nope"}`,
		`{"title":"t","instruction":"x","repository_id":"` + repoID + `","runtime":"codex"}`,
		`{"title":"t","instruction":"x","repository_id":"` + repoID + `","budget_usd":1000}`,
		`{"title":"t","instruction":"x","repository_id":"` + repoID + `","unknown":1}`,
	} {
		if resp, body := e.do(t, "POST", "/api/tasks", bad, nil); resp.StatusCode != 400 {
			t.Fatalf("%s -> %d %v", bad, resp.StatusCode, body)
		}
	}

	resp, body := e.do(t, "POST", "/api/tasks", `{"title":"t","instruction":"do it","repository_id":"`+repoID+`","timeout_sec":600}`, nil)
	if resp.StatusCode != 201 || body["state"] != "PENDING" || body["base_branch"] != "main" || e.wakes != 1 {
		t.Fatalf("create: %d %v wakes=%d", resp.StatusCode, body, e.wakes)
	}
	id := body["id"].(string)
	if lim := body["limits"].(map[string]any); lim["timeout_sec"].(float64) != 600 || lim["budget_usd"].(float64) != 5 {
		t.Fatalf("limits %v", lim)
	}
	if body["research"] != true || body["plan"] != "" {
		t.Fatalf("research should default to the server default: %v", body)
	}

	if resp, _ := e.do(t, "POST", "/api/tasks/"+id+"/retry", "", nil); resp.StatusCode != 409 {
		t.Fatalf("retry pending: %d", resp.StatusCode)
	}
	if resp, body := e.do(t, "POST", "/api/tasks/"+id+"/cancel", "", nil); resp.StatusCode != 202 || body["state"] != "CANCELLED" {
		t.Fatalf("cancel: %d %v", resp.StatusCode, body)
	}
	if resp, body := e.do(t, "POST", "/api/tasks/"+id+"/retry", "", nil); resp.StatusCode != 200 || body["state"] != "PENDING" || body["attempt"].(float64) != 2 {
		t.Fatalf("retry: %d %v", resp.StatusCode, body)
	}
	resp, body = e.do(t, "GET", "/api/tasks?state=PENDING&limit=10", "", nil)
	if resp.StatusCode != 200 || len(body["tasks"].([]any)) != 1 {
		t.Fatalf("list: %v", body)
	}
	if resp, _ := e.do(t, "GET", "/api/tasks?state=BOGUS", "", nil); resp.StatusCode != 400 {
		t.Fatal("bogus state filter")
	}
	_, body = e.do(t, "GET", "/api/tasks/"+id+"/events", "", nil)
	if n := len(body["events"].([]any)); n != 3 {
		t.Fatalf("events %d", n)
	}
	if resp, _ := e.do(t, "GET", "/api/tasks/nope", "", nil); resp.StatusCode != 404 {
		t.Fatal("404 expected")
	}
	if resp, _ := e.do(t, "DELETE", "/api/repositories/"+repoID, "", nil); resp.StatusCode != 409 {
		t.Fatal("repo with tasks must not be deletable")
	}
}

func TestTaskStreamResumesFromLastEventID(t *testing.T) {
	e := setup(t)
	repoID := e.repo(t)
	_, body := e.do(t, "POST", "/api/tasks", `{"title":"t","instruction":"x","repository_id":"`+repoID+`"}`, nil)
	id := body["id"].(string)
	ctx := context.Background()
	ex := &store.Execution{TaskID: id, Attempt: 1, Phase: "IMPLEMENTING", Kind: "agent", Command: "x"}
	_ = e.st.CreateExecution(ctx, ex)
	_ = e.st.AppendLogs(ctx, id, ex.ID, []store.NewLogEntry{{TS: time.Now(), Stream: "stdout", Kind: "text", Content: "one"}, {TS: time.Now(), Stream: "stdout", Kind: "text", Content: "two"}})
	logs, _ := e.st.ListLogs(ctx, id, 0, 10)

	req, _ := http.NewRequest("GET", e.srv.URL+"/api/tasks/"+id+"/stream", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Last-Event-ID", jsonNum(logs[0].ID))
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	resp, err := http.DefaultClient.Do(req.WithContext(cctx))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatal(resp.Header)
	}
	sc := bufio.NewScanner(resp.Body)
	var got []string
	go func() {
		time.Sleep(200 * time.Millisecond)
		_ = e.st.AppendLogs(ctx, id, ex.ID, []store.NewLogEntry{{TS: time.Now(), Stream: "stdout", Kind: "text", Content: "three"}})
	}()
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "event: ") || strings.HasPrefix(line, "data: ") && strings.Contains(line, `"content"`) {
			got = append(got, line)
		}
		if strings.Contains(line, `"three"`) {
			break
		}
	}
	joined := strings.Join(got, "\n")
	if !strings.HasPrefix(joined, "event: state") || strings.Contains(joined, `"one"`) || !strings.Contains(joined, `"two"`) || !strings.Contains(joined, `"three"`) {
		t.Fatalf("stream:\n%s", joined)
	}
}

func jsonNum(n int64) string { b, _ := json.Marshal(n); return string(b) }

func TestResearchOverride(t *testing.T) {
	e := setup(t)
	repoID := e.repo(t)
	if _, body := e.do(t, "POST", "/api/tasks", `{"title":"t","instruction":"x","repository_id":"`+repoID+`","research":false}`, nil); body["research"] != false {
		t.Fatalf("research override: %v", body)
	}
}

func TestListAllExecutions(t *testing.T) {
	e := setup(t)
	repoID := e.repo(t)
	ctx := context.Background()
	_, body := e.do(t, "POST", "/api/tasks", `{"title":"exec list","instruction":"x","repository_id":"`+repoID+`"}`, nil)
	taskID := body["id"].(string)
	var ids []string
	for i := 0; i < 3; i++ {
		ex := &store.Execution{TaskID: taskID, Attempt: 1, Phase: "IMPLEMENTING", Kind: "agent", Command: "claude -p <prompt>"}
		if err := e.st.CreateExecution(ctx, ex); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, ex.ID)
	}
	_ = e.st.FinishExecution(ctx, ids[0], store.ExecutionResult{Status: store.ExecFailed, ErrorMessage: "boom"})

	_, body = e.do(t, "GET", "/api/executions?limit=2", "", nil)
	list := body["executions"].([]any)
	first := list[0].(map[string]any)
	if len(list) != 2 || first["id"] != ids[2] || first["task_title"] != "exec list" || first["task_state"] != "PENDING" || body["next_cursor"] != ids[1] {
		t.Fatalf("page 1: %v", body)
	}
	if _, has := first["log_path"]; has {
		t.Fatal("internal paths must not be exposed")
	}
	_, body = e.do(t, "GET", "/api/executions?limit=2&cursor="+ids[1], "", nil)
	if list := body["executions"].([]any); len(list) != 1 || list[0].(map[string]any)["id"] != ids[0] || body["next_cursor"] != "" {
		t.Fatalf("page 2: %v", body)
	}
	_, body = e.do(t, "GET", "/api/executions?status=failed", "", nil)
	if list := body["executions"].([]any); len(list) != 1 || list[0].(map[string]any)["error_message"] != "boom" {
		t.Fatalf("status filter: %v", body)
	}
	if resp, _ := e.do(t, "GET", "/api/executions?status=bogus", "", nil); resp.StatusCode != 400 {
		t.Fatalf("bad status: %d", resp.StatusCode)
	}
	if resp, _ := e.do(t, "GET", "/api/executions", "", map[string]string{"Authorization": "Bearer nope"}); resp.StatusCode != 401 {
		t.Fatalf("unauthenticated: %d", resp.StatusCode)
	}
}

func TestListAllExecutionsFilters(t *testing.T) {
	e := setup(t)
	repoID := e.repo(t)
	ctx := context.Background()
	mk := func(title string, statuses ...string) []string {
		_, body := e.do(t, "POST", "/api/tasks", `{"title":"`+title+`","instruction":"x","repository_id":"`+repoID+`"}`, nil)
		var ids []string
		for _, st := range statuses {
			ex := &store.Execution{TaskID: body["id"].(string), Attempt: 1, Phase: "IMPLEMENTING", Kind: "agent", Command: "x"}
			if err := e.st.CreateExecution(ctx, ex); err != nil {
				t.Fatal(err)
			}
			if st != store.ExecRunning {
				_ = e.st.FinishExecution(ctx, ex.ID, store.ExecutionResult{Status: st})
			}
			ids = append(ids, ex.ID)
		}
		return ids
	}
	a := mk("A", store.ExecFailed, store.ExecSucceeded)
	b := mk("B", store.ExecKilled, store.ExecRunning, store.ExecFailed)

	got := func(path string) (ids []string, titles []string, next string) {
		_, body := e.do(t, "GET", path, "", nil)
		for _, x := range body["executions"].([]any) {
			m := x.(map[string]any)
			ids = append(ids, m["id"].(string))
			titles = append(titles, m["task_title"].(string))
		}
		return ids, titles, body["next_cursor"].(string)
	}
	// Several statuses, across tasks, newest first.
	ids, titles, _ := got("/api/executions?status=failed,killed")
	if strings.Join(ids, ",") != strings.Join([]string{b[2], b[0], a[0]}, ",") || strings.Join(titles, ",") != "B,B,A" {
		t.Fatalf("multi status: %v %v", ids, titles)
	}
	// Status filter combined with a cursor.
	ids, _, next := got("/api/executions?status=failed,killed&limit=1")
	if len(ids) != 1 || ids[0] != b[2] || next != b[2] {
		t.Fatalf("page 1: %v next=%s", ids, next)
	}
	ids, _, _ = got("/api/executions?status=failed,killed&limit=2&cursor=" + next)
	if strings.Join(ids, ",") != b[0]+","+a[0] {
		t.Fatalf("page 2: %v", ids)
	}
}

func TestRepositoryCommandsValidation(t *testing.T) {
	e := setup(t)
	id := e.repo(t)
	resp, body := e.do(t, "PATCH", "/api/repositories/"+id, `{"setup_command":"  pnpm install  ","verify_command":"make test"}`, nil)
	if resp.StatusCode != 200 || body["setup_command"] != "pnpm install" || body["verify_command"] != "make test" {
		t.Fatalf("%d %v", resp.StatusCode, body)
	}
	long := strings.Repeat("x", 4097)
	for _, bad := range []string{`{"verify_command":"` + long + `"}`, `{"setup_command":"a\u0000b"}`} {
		if resp, _ := e.do(t, "PATCH", "/api/repositories/"+id, bad, nil); resp.StatusCode != 400 {
			t.Fatalf("%.40s -> %d", bad, resp.StatusCode)
		}
	}
}

func TestCreatePRNeedsRemote(t *testing.T) {
	e := setup(t)
	id := e.repo(t)
	if resp, body := e.do(t, "PATCH", "/api/repositories/"+id, `{"create_pr":true}`, nil); resp.StatusCode != 400 {
		t.Fatalf("without a remote: %d %v", resp.StatusCode, body)
	}
	rp, _ := e.st.GetRepository(context.Background(), id)
	rp.RemoteURL = "git@github.com:o/r.git"
	if err := e.st.UpdateRepository(context.Background(), rp); err != nil {
		t.Fatal(err)
	}
	resp, body := e.do(t, "PATCH", "/api/repositories/"+id, `{"create_pr":true}`, nil)
	if resp.StatusCode != 200 || body["create_pr"] != true {
		t.Fatalf("%d %v", resp.StatusCode, body)
	}
}

func TestCleanupEndpoint(t *testing.T) {
	e := setup(t)
	repo := e.repo(t)
	create := func(title string) string {
		_, body := e.do(t, "POST", "/api/tasks", `{"repository_id":"`+repo+`","title":"`+title+`","instruction":"x"}`, nil)
		return body["id"].(string)
	}
	id := create("ok")
	if resp, _ := e.do(t, "POST", "/api/tasks/"+id+"/cleanup", "", nil); resp.StatusCode != 409 {
		t.Fatalf("pending task: %d", resp.StatusCode)
	}
	e.do(t, "POST", "/api/tasks/"+id+"/cancel", "", nil)
	resp, body := e.do(t, "POST", "/api/tasks/"+id+"/cleanup", "", nil)
	if resp.StatusCode != 200 || body["worktree_removed_at"] == nil {
		t.Fatalf("%d %v", resp.StatusCode, body)
	}
	dirty := create("dirty")
	e.do(t, "POST", "/api/tasks/"+dirty+"/cancel", "", nil)
	if resp, body := e.do(t, "POST", "/api/tasks/"+dirty+"/cleanup", "", nil); resp.StatusCode != 409 || body["error"].(map[string]any)["code"] != "worktree_dirty" {
		t.Fatalf("%d %v", resp.StatusCode, body)
	}
}

func TestTailscaleIdentity(t *testing.T) {
	e := setup(t)
	ts := func(login string, extra map[string]string) map[string]string {
		h := map[string]string{"Authorization": "", "Tailscale-User-Login": login}
		for k, v := range extra {
			h[k] = v
		}
		return h
	}
	resp, body := e.do(t, "GET", "/api/session", "", ts("alice@example.com", nil))
	if resp.StatusCode != 200 || body["method"] != "tailscale" || body["user"] != "alice@example.com" {
		t.Fatalf("allowed user: %d %v", resp.StatusCode, body)
	}
	if resp, _ := e.do(t, "GET", "/api/tasks", "", ts("mallory@example.com", nil)); resp.StatusCode != 401 {
		t.Fatalf("other user: %d", resp.StatusCode)
	}
	// State changes need the same CSRF protection as cookie sessions.
	if resp, _ := e.do(t, "POST", "/api/repositories", `{"local_path":"/nope"}`, ts("alice@example.com", nil)); resp.StatusCode != 403 {
		t.Fatalf("POST without Origin: %d", resp.StatusCode)
	}
	if resp, _ := e.do(t, "POST", "/api/repositories", `{"local_path":"/nope"}`, ts("alice@example.com", map[string]string{"Origin": "http://localhost:3000"})); resp.StatusCode != 400 {
		t.Fatalf("POST with allowed Origin should reach validation: %d", resp.StatusCode)
	}

	// The header is trusted only from loopback (where tailscale serve connects from).
	a := newAuth(token, true, nil, []string{"alice@example.com"})
	req := httptest.NewRequest("GET", "/api/tasks", nil)
	req.Header.Set("Tailscale-User-Login", "alice@example.com")
	req.Host = "127.0.0.1:8080"
	req.RemoteAddr = "100.64.0.7:51000"
	if a.identify(req) != authNone {
		t.Fatal("identity header from a non-loopback peer must be ignored")
	}
	req.RemoteAddr = "[::1]:51000"
	if a.identify(req) != authTailscale {
		t.Fatal("identity header from loopback must be accepted")
	}
	if newAuth(token, true, nil, nil).identify(req) != authNone {
		t.Fatal("header auth must be off without an allowlist")
	}
	// DNS rebinding: a page on attacker.example rebound to 127.0.0.1 connects
	// from loopback but sends its own Host.
	rb := newAuth(token, true, []string{"https://mini.tail1234.ts.net"}, []string{"alice@example.com"})
	for host, want := range map[string]authKind{
		"attacker.example:8080":    authNone,
		"127.0.0.1:8080":           authTailscale,
		"localhost:8080":           authTailscale,
		"[::1]:8080":               authTailscale,
		"mini.tail1234.ts.net":     authTailscale,
		"Mini.Tail1234.ts.net:443": authTailscale,
	} {
		req.Host = host
		if got := rb.identify(req); got != want {
			t.Errorf("Host %s: %v, want %v", host, got, want)
		}
	}
}

func TestStrippedAPIPrefix(t *testing.T) {
	e := setup(t)
	// As forwarded by a proxy that strips the /api mount point.
	if resp, body := e.do(t, "GET", "/session", "", nil); resp.StatusCode != 200 || body["authenticated"] != true {
		t.Fatalf("%d %v", resp.StatusCode, body)
	}
	if resp, _ := e.do(t, "GET", "/healthz", "", map[string]string{"Authorization": ""}); resp.StatusCode != 200 {
		t.Fatalf("healthz %d", resp.StatusCode)
	}
}

func TestSetWorkers(t *testing.T) {
	e := setup(t)
	resp, body := e.do(t, "PUT", "/api/system/workers", `{"max":3}`, nil)
	if resp.StatusCode != 200 || body["max"] != float64(3) || body["limit"] != float64(4) {
		t.Fatalf("%d %v", resp.StatusCode, body)
	}
	if v, ok, _ := e.st.GetSetting(context.Background(), store.SettingMaxWorkers); !ok || v != "3" {
		t.Fatalf("not persisted: %q %v", v, ok)
	}
	for _, bad := range []string{`{"max":0}`, `{"max":5}`, `{}`, `{"max":"2"}`} {
		if resp, _ := e.do(t, "PUT", "/api/system/workers", bad, nil); resp.StatusCode != 400 {
			t.Errorf("%s: %d", bad, resp.StatusCode)
		}
	}
	_, sys := e.do(t, "GET", "/api/system", "", nil)
	if w := sys["workers"].(map[string]any); w["max"] != float64(3) {
		t.Fatalf("system %v", sys)
	}
}

func TestRepositoryMaxConcurrent(t *testing.T) {
	e := setup(t)
	path := "/api/repositories/" + e.repo(t)
	if resp, body := e.do(t, "PATCH", path, `{"max_concurrent":2}`, nil); resp.StatusCode != 200 || body["max_concurrent"] != float64(2) {
		t.Fatalf("%d %v", resp.StatusCode, body)
	}
	for _, bad := range []string{`{"max_concurrent":-1}`, `{"max_concurrent":17}`} {
		if resp, _ := e.do(t, "PATCH", path, bad, nil); resp.StatusCode != 400 {
			t.Errorf("%s: %d", bad, resp.StatusCode)
		}
	}
}

// waiting creates a task and moves it to WAITING_APPROVAL.
func (e *testEnv) waiting(t *testing.T, repo, title string) string {
	t.Helper()
	_, body := e.do(t, "POST", "/api/tasks", `{"repository_id":"`+repo+`","title":"`+title+`","instruction":"x"}`, nil)
	id := body["id"].(string)
	for _, step := range [][2]task.State{{task.Pending, task.Implementing}, {task.Implementing, task.CreatingPR}, {task.CreatingPR, task.WaitingApproval}} {
		if _, err := e.st.TransitionTask(context.Background(), id, store.Transition{From: step[0], To: step[1], Actor: store.ActorSystem}); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.st.SetTaskCommit(context.Background(), id, "abc123"); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestApproveAndReject(t *testing.T) {
	e := setup(t)
	repo := e.repo(t)
	id := e.waiting(t, repo, "ok")
	if resp, body := e.do(t, "POST", "/api/tasks/"+id+"/approve", `{"comment":"ship it","commit_sha":"abc123"}`, nil); resp.StatusCode != 200 || body["state"] != "CREATING_PR" {
		t.Fatalf("approve: %d %v", resp.StatusCode, body)
	}
	if resp, _ := e.do(t, "POST", "/api/tasks/"+id+"/approve", `{"commit_sha":"abc123"}`, nil); resp.StatusCode != 409 {
		t.Fatalf("approve twice: %d", resp.StatusCode)
	}
	_, list := e.do(t, "GET", "/api/tasks/"+id+"/approvals", "", nil)
	if a := list["approvals"].([]any); len(a) != 1 || a[0].(map[string]any)["comment"] != "ship it" || a[0].(map[string]any)["decision"] != "approved" {
		t.Fatalf("approvals %v", list)
	}

	rej := e.waiting(t, repo, "no")
	if resp, body := e.do(t, "POST", "/api/tasks/"+rej+"/reject", "", nil); resp.StatusCode != 200 || body["state"] != "FAILED" || body["error"].(map[string]any)["code"] != "rejected" {
		t.Fatalf("reject: %d %v", resp.StatusCode, body)
	}
	gone := e.waiting(t, repo, "gone")
	stale := e.waiting(t, repo, "stale")
	if resp, _ := e.do(t, "POST", "/api/tasks/"+stale+"/approve", `{}`, nil); resp.StatusCode != 400 {
		t.Fatalf("approve without commit_sha: %d", resp.StatusCode)
	}
	if resp, body := e.do(t, "POST", "/api/tasks/"+stale+"/approve", `{"commit_sha":"other"}`, nil); resp.StatusCode != 409 || body["error"].(map[string]any)["code"] != "stale_review" {
		t.Fatalf("stale: %d %v", resp.StatusCode, body)
	}
	if resp, body := e.do(t, "POST", "/api/tasks/"+gone+"/approve", `{"commit_sha":"abc123"}`, nil); resp.StatusCode != 409 || body["error"].(map[string]any)["code"] != "worktree_missing" {
		t.Fatalf("missing worktree: %d %v", resp.StatusCode, body)
	}
	big := `{"comment":"` + strings.Repeat("x", 4001) + `"}`
	if resp, _ := e.do(t, "POST", "/api/tasks/"+gone+"/reject", big, nil); resp.StatusCode != 400 {
		t.Fatalf("long comment: %d", resp.StatusCode)
	}
}

func TestTaskDiff(t *testing.T) {
	e := setup(t)
	repo := e.repo(t)
	rp, _ := e.st.GetRepository(context.Background(), repo)
	dir := rp.LocalPath
	gitCmd(t, dir, "-c", "user.email=t@e", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "init")
	gitCmd(t, dir, "checkout", "-q", "-b", "agent/x")
	if err := os.WriteFile(filepath.Join(dir, "new.txt"), []byte("hello\nsecret ghp_0123456789abcdefghijABCDEFGHIJ012345\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, dir, "add", "new.txt")
	gitCmd(t, dir, "-c", "user.email=t@e", "-c", "user.name=t", "commit", "-q", "-m", "add")

	// Review happens in a linked worktree of the registered repository.
	wt := filepath.Join(t.TempDir(), "wt")
	gitCmd(t, dir, "checkout", "-q", "main")
	gitCmd(t, dir, "worktree", "add", "-q", wt, "agent/x")
	id := e.waiting(t, repo, "ok")
	if err := e.st.SetTaskWorkspace(context.Background(), id, store.TaskWorkspace{Branch: "agent/x", WorktreePath: wt}); err != nil {
		t.Fatal(err)
	}
	resp, body := e.do(t, "GET", "/api/tasks/"+id+"/diff", "", nil)
	diff, _ := body["diff"].(string)
	if resp.StatusCode != 200 || !strings.Contains(diff, "new.txt") || !strings.Contains(diff, "+hello") {
		t.Fatalf("%d %v", resp.StatusCode, body)
	}
	if strings.Contains(diff, "ghp_0123456789") {
		t.Fatal("diff must be redacted")
	}
	if sha, _ := body["commit_sha"].(string); len(sha) != 40 {
		t.Fatalf("commit_sha must be the HEAD the diff was computed from: %v", body["commit_sha"])
	}
	// The main worktree is not a task worktree: refused.
	if err := e.st.SetTaskWorkspace(context.Background(), id, store.TaskWorkspace{Branch: "agent/x", WorktreePath: dir}); err != nil {
		t.Fatal(err)
	}
	if resp, _ := e.do(t, "GET", "/api/tasks/"+id+"/diff", "", nil); resp.StatusCode != 409 {
		t.Fatalf("unverified worktree: %d", resp.StatusCode)
	}
	other := e.waiting(t, repo, "none")
	if resp, _ := e.do(t, "GET", "/api/tasks/"+other+"/diff", "", nil); resp.StatusCode != 409 {
		t.Fatalf("no worktree: %d", resp.StatusCode)
	}
}

func gitCmd(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
}

func TestSchedulesCRUD(t *testing.T) {
	e := setup(t)
	repo := e.repo(t)
	resp, body := e.do(t, "POST", "/api/schedules", `{"repository_id":"`+repo+`","title":"nightly","instruction":"update deps","cron":"0  3 * * *"}`, nil)
	if resp.StatusCode != 201 || body["cron"] != "0 3 * * *" || body["next_run_at"] == nil || body["enabled"] != true {
		t.Fatalf("create: %d %v", resp.StatusCode, body)
	}
	id := body["id"].(string)
	next, _ := time.Parse(time.RFC3339Nano, body["next_run_at"].(string))
	if l := next.In(time.Local); l.Hour() != 3 || l.Minute() != 0 || !next.After(time.Now()) {
		t.Fatalf("next run %v", l)
	}
	for _, bad := range []string{
		`{"repository_id":"` + repo + `","title":"x","instruction":"y","cron":"61 * * * *"}`,
		`{"repository_id":"` + repo + `","title":"x","instruction":"y","cron":"0 0 30 2 *"}`,
		`{"repository_id":"` + repo + `","title":"x","instruction":"y","cron":"*/5 * * * *"}`,
		`{"repository_id":"` + repo + `","title":"","instruction":"y","cron":"0 * * * *"}`,
		`{"repository_id":"nope","title":"x","instruction":"y","cron":"0 * * * *"}`,
		`{"repository_id":"` + repo + `","title":"x","instruction":"y","cron":"0 * * * *","budget_usd":1000}`,
	} {
		if resp, _ := e.do(t, "POST", "/api/schedules", bad, nil); resp.StatusCode != 400 {
			t.Errorf("%s: %d", bad, resp.StatusCode)
		}
	}
	resp, body = e.do(t, "PATCH", "/api/schedules/"+id, `{"enabled":false}`, nil)
	if resp.StatusCode != 200 || body["enabled"] != false || body["next_run_at"] != nil {
		t.Fatalf("disable: %d %v", resp.StatusCode, body)
	}
	if resp, _ := e.do(t, "PATCH", "/api/schedules/"+id, `{"repository_id":"x"}`, nil); resp.StatusCode != 400 {
		t.Fatalf("repo change: %d", resp.StatusCode)
	}
	_, list := e.do(t, "GET", "/api/schedules", "", nil)
	if n := len(list["schedules"].([]any)); n != 1 {
		t.Fatalf("list %d", n)
	}
	if resp, _ := e.do(t, "DELETE", "/api/schedules/"+id, "", nil); resp.StatusCode != 204 {
		t.Fatalf("delete %d", resp.StatusCode)
	}
	if resp, _ := e.do(t, "GET", "/api/schedules/"+id, "", nil); resp.StatusCode != 404 {
		t.Fatalf("get deleted %d", resp.StatusCode)
	}
}

func TestRepoIssueLabel(t *testing.T) {
	e := setup(t)
	id := e.repo(t)
	if resp, _ := e.do(t, "PATCH", "/api/repositories/"+id, `{"issue_label":"agent"}`, nil); resp.StatusCode != 400 {
		t.Fatalf("label without a GitHub remote: %d", resp.StatusCode)
	}
	rp, _ := e.st.GetRepository(context.Background(), id)
	rp.RemoteURL = "https://ghe.example.com/o/r.git"
	if err := e.st.UpdateRepository(context.Background(), rp); err != nil {
		t.Fatal(err)
	}
	if resp, _ := e.do(t, "PATCH", "/api/repositories/"+id, `{"issue_label":"agent"}`, nil); resp.StatusCode != 400 {
		t.Fatalf("label on a non-github.com remote: %d", resp.StatusCode)
	}
	rp.RemoteURL = "https://github.com/o/r.git"
	if err := e.st.UpdateRepository(context.Background(), rp); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{`"a,b"`, `"tab\there"`, `"` + strings.Repeat("x", 51) + `"`} {
		if resp, _ := e.do(t, "PATCH", "/api/repositories/"+id, `{"issue_label":`+bad+`}`, nil); resp.StatusCode != 400 {
			t.Errorf("%s: %d", bad, resp.StatusCode)
		}
	}
	resp, body := e.do(t, "PATCH", "/api/repositories/"+id, `{"issue_label":" agent task "}`, nil)
	if resp.StatusCode != 200 || body["issue_label"] != "agent task" {
		t.Fatalf("%d %v", resp.StatusCode, body)
	}
	if resp, body := e.do(t, "PATCH", "/api/repositories/"+id, `{"issue_label":""}`, nil); resp.StatusCode != 200 || body["issue_label"] != "" {
		t.Fatalf("clear: %d %v", resp.StatusCode, body)
	}
}
