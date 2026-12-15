package claudecode

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/runtime"
)

func TestParseLine(t *testing.T) {
	evs, res := parseLine([]byte(`{"type":"assistant","message":{"content":[{"type":"text","text":"hi"},{"type":"tool_use","name":"Read","input":{"file_path":"/x"}},{"type":"thinking","thinking":"..."}]}}`))
	if res != nil || len(evs) != 2 || evs[0].Kind != "text" || evs[1].Content != `Read {"file_path":"/x"}` {
		t.Fatalf("assistant: %+v", evs)
	}
	evs, _ = parseLine([]byte(`{"type":"user","message":{"content":[{"type":"tool_result","is_error":true,"content":"nope"}]}}`))
	if len(evs) != 1 || evs[0].Content != "[error] nope" {
		t.Fatalf("tool_result: %+v", evs)
	}
	evs, res = parseLine([]byte(`{"type":"result","subtype":"error_max_budget_usd","is_error":true,"total_cost_usd":1.36,"session_id":"s","result":null,"errors":["Reached maximum budget ($0.3)"]}`))
	if res == nil || res.Subtype != "error_max_budget_usd" || res.TotalCostUSD != 1.36 || len(evs) != 1 {
		t.Fatalf("result: %+v %+v", res, evs)
	}
	evs, _ = parseLine([]byte("not json"))
	if len(evs) != 1 || evs[0].Kind != "raw" {
		t.Fatalf("raw: %+v", evs)
	}
	evs, _ = parseLine([]byte(`{"type":"system","subtype":"permission_denied","tool_name":"Bash"}`))
	if len(evs) != 1 || evs[0].Content != "permission denied: Bash" {
		t.Fatalf("permission_denied: %+v", evs)
	}
	if evs, _ := parseLine([]byte("   ")); evs != nil {
		t.Fatal("blank line should be ignored")
	}
}

func TestArgs(t *testing.T) {
	r := New("claude", "sonnet", []string{"Bash(go test:*)"})
	args, err := r.Args(runtime.RunSpec{Prompt: "do it", SessionID: "sid", Mode: runtime.ModeEdit, MaxBudgetUSD: 2.5})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, " ")
	for _, want := range []string{"-p", "--output-format stream-json", "--permission-mode acceptEdits", "--session-id sid", "--max-budget-usd 2.50", "--model sonnet"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in %s", want, joined)
		}
	}
	if args[len(args)-1] != "do it" {
		t.Error("prompt must be last")
	}
	if j := slices.Index(args, "--setting-sources"); j < 0 || args[j+1] != "user" || !slices.Contains(args, "--strict-mcp-config") {
		t.Fatalf("project settings / MCP must not be loaded: %v", args)
	}
	i := slices.Index(args, "--settings")
	var settings struct {
		Permissions struct{ Allow, Deny []string } `json:"permissions"`
	}
	if err := json.Unmarshal([]byte(args[i+1]), &settings); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(settings.Permissions.Deny, "Bash(git push:*)") || settings.Permissions.Allow[0] != "Bash(go test:*)" {
		t.Fatalf("settings %+v", settings)
	}

	args, _ = r.Args(runtime.RunSpec{Prompt: "p", SessionID: "sid", Resume: true, Mode: runtime.ModeReadOnly})
	joined = strings.Join(args, " ")
	if !strings.Contains(joined, "--resume sid") || !strings.Contains(joined, "--permission-mode plan") {
		t.Fatal(joined)
	}
	if _, err := r.Args(runtime.RunSpec{Prompt: "--dangerously-skip-permissions"}); err == nil {
		t.Fatal("prompt starting with '-' must be rejected")
	}
	if !strings.HasSuffix(r.CommandLine(runtime.RunSpec{Prompt: "secret", SessionID: "s"}), "<prompt>") {
		t.Fatal("prompt should be elided")
	}
}

func run(t *testing.T, mode string) (runtime.Result, []runtime.Event) {
	t.Helper()
	dir := t.TempDir()
	bin, _ := filepath.Abs("testdata/fake-claude.sh")
	r := New(bin, "", nil)
	h, err := r.Start(context.Background(), runtime.RunSpec{
		WorkDir: dir, Prompt: "task FAKE_MODE=" + mode, SessionID: "11111111-2222-4333-8444-555555555555",
		StdoutPath: filepath.Join(dir, "out.ndjson"), StderrPath: filepath.Join(dir, "err.log"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if h.PID() <= 0 {
		t.Fatal("no pid")
	}
	var evs []runtime.Event
	done := make(chan struct{})
	go func() {
		for e := range h.Events() {
			evs = append(evs, e)
		}
		close(done)
	}()
	if mode == "hang" {
		time.Sleep(300 * time.Millisecond)
		h.Stop(200 * time.Millisecond)
	}
	res, err := h.Wait()
	if err != nil {
		t.Fatal(err)
	}
	<-done
	return res, evs
}

func TestStartSuccess(t *testing.T) {
	res, evs := run(t, "ok")
	if !res.Success || res.CostUSD != 0.1234 || res.Summary != "done!" || res.SessionID != "11111111-2222-4333-8444-555555555555" {
		t.Fatalf("result %+v", res)
	}
	var kinds []string
	for _, e := range evs {
		kinds = append(kinds, e.Stream+"/"+e.Kind)
	}
	for _, want := range []string{"stdout/system", "stdout/text", "stdout/tool_use", "stdout/tool_result", "stdout/result", "stderr/raw"} {
		if !slices.Contains(kinds, want) {
			t.Errorf("missing %s in %v", want, kinds)
		}
	}
}

func TestStartFailures(t *testing.T) {
	res, _ := run(t, "fail")
	if res.Success || res.ExitCode != 1 || res.ErrorMessage != "boom" {
		t.Fatalf("fail: %+v", res)
	}
	res, _ = run(t, "budget")
	if res.Success || !res.BudgetHit || res.CostUSD != 1.5 {
		t.Fatalf("budget: %+v", res)
	}
	res, _ = run(t, "okthenterm")
	if !res.Success || res.ExitCode != 143 {
		t.Fatalf("success result must win over exit code: %+v", res)
	}
	res, _ = run(t, "noresult")
	if res.Success || res.ExitCode != 2 || !strings.Contains(res.ErrorMessage, "without a result") {
		t.Fatalf("noresult: %+v", res)
	}
	res, _ = run(t, "hang")
	if res.Success || res.ExitCode != -1 {
		t.Fatalf("hang: %+v", res)
	}
}
