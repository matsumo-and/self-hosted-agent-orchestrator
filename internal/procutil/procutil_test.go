package procutil

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func spec(t *testing.T, script string) Spec {
	dir := t.TempDir()
	return Spec{
		Path:       "/bin/sh",
		Args:       []string{"-c", script},
		Dir:        dir,
		Env:        []string{"PATH=/usr/bin:/bin"},
		StdoutPath: filepath.Join(dir, "out"),
		StderrPath: filepath.Join(dir, "err"),
	}
}

func TestStartWritesOutputAndExitCode(t *testing.T) {
	s := spec(t, `echo hello; echo oops >&2; exit 3`)
	p, err := Start(s)
	if err != nil {
		t.Fatal(err)
	}
	code, err := p.Wait()
	if err != nil || code != 3 {
		t.Fatalf("code=%d err=%v", code, err)
	}
	out, _ := os.ReadFile(s.StdoutPath)
	errOut, _ := os.ReadFile(s.StderrPath)
	if string(out) != "hello\n" || string(errOut) != "oops\n" {
		t.Fatalf("out=%q err=%q", out, errOut)
	}
}

func TestStopKillsWholeGroup(t *testing.T) {
	// The child ignores SIGTERM and spawns a grandchild; both must die.
	s := spec(t, `trap '' TERM; sleep 60 & echo $! > grandchild; wait`)
	p, err := Start(s)
	if err != nil {
		t.Fatal(err)
	}
	var gpid string
	for i := 0; i < 50 && gpid == ""; i++ {
		b, _ := os.ReadFile(filepath.Join(s.Dir, "grandchild"))
		gpid = strings.TrimSpace(string(b))
		time.Sleep(50 * time.Millisecond)
	}
	if !Alive(p.PID, p.StartedAt) {
		t.Fatal("should be alive")
	}
	start := time.Now()
	p.Stop(300 * time.Millisecond)
	if time.Since(start) > 5*time.Second {
		t.Fatal("stop took too long")
	}
	if exists(p.PID) {
		t.Fatal("leader still alive")
	}
	n, err := strconv.Atoi(gpid)
	if err != nil {
		t.Fatalf("grandchild pid %q: %v", gpid, err)
	}
	// Give init a moment to reap the killed grandchild.
	for i := 0; i < 20 && exists(n); i++ {
		time.Sleep(50 * time.Millisecond)
	}
	if st, _ := StartTime(n); st != "" {
		t.Fatalf("grandchild %d still running", n)
	}
}

func TestAliveDetectsPIDReuse(t *testing.T) {
	p, err := Start(spec(t, `sleep 5`))
	if err != nil {
		t.Fatal(err)
	}
	defer p.Stop(time.Second)
	if p.StartedAt == "" {
		t.Fatal("no start time")
	}
	if !Alive(p.PID, p.StartedAt) {
		t.Fatal("expected alive")
	}
	if Alive(p.PID, "Thu Jan  1 00:00:00 1970") {
		t.Fatal("start time mismatch must report not alive")
	}
}

func TestFilterEnv(t *testing.T) {
	got := FilterEnv([]string{"PATH=/bin", "GH_TOKEN=secret", "HOME=/h", "BAD"}, []string{"PATH", "HOME"})
	if strings.Join(got, ",") != "PATH=/bin,HOME=/h" {
		t.Fatalf("got %v", got)
	}
}

func TestKillGroupWithDeadLeader(t *testing.T) {
	s := spec(t, `trap '' TERM; sleep 30 & echo $! > child; exit 0`)
	p, err := Start(s)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = p.Wait() // leader gone, child (ignoring SIGTERM) survives in the group
	b, _ := os.ReadFile(filepath.Join(s.Dir, "child"))
	child, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || !exists(child) {
		t.Fatalf("child not running: %q %v", b, err)
	}
	if !KillGroup(p.PGID, p.PID, p.StartedAt, 300*time.Millisecond) {
		t.Fatal("expected the group to be found")
	}
	for i := 0; i < 40 && groupExists(p.PGID); i++ {
		time.Sleep(50 * time.Millisecond)
	}
	if groupExists(p.PGID) {
		t.Fatal("group survived")
	}
}

func TestKillGroupRefusesUnverifiedIdentity(t *testing.T) {
	p, err := Start(spec(t, `sleep 5`))
	if err != nil {
		t.Fatal(err)
	}
	defer p.Stop(time.Second)
	if KillGroup(p.PGID, p.PID, "", 100*time.Millisecond) {
		t.Fatal("must not act without a start time")
	}
	if KillGroup(p.PGID, p.PID, "Thu Jan  1 00:00:00 1970", 100*time.Millisecond) {
		t.Fatal("must not act on a reused PID")
	}
	if !exists(p.PID) {
		t.Fatal("process was signalled")
	}
}

func TestWatch(t *testing.T) {
	dir := t.TempDir()
	p, err := Start(Spec{Path: "/bin/sh", Args: []string{"-c", "trap '' TERM; sleep 30"}, Dir: dir, Env: []string{"PATH=/bin:/usr/bin"},
		StdoutPath: filepath.Join(dir, "o"), StderrPath: filepath.Join(dir, "e")})
	if err != nil {
		t.Fatal(err)
	}
	w := Watch(p.PID, p.PGID, p.StartedAt, 50*time.Millisecond)
	select {
	case <-w.Done():
		t.Fatal("done while the process is alive")
	case <-time.After(200 * time.Millisecond):
	}
	w.Stop(200 * time.Millisecond) // TERM is ignored, so this needs the SIGKILL fallback
	if code, _ := w.Wait(); code != -1 {
		t.Fatalf("exit code %d", code)
	}
	<-p.Done()

	// A wrong start time (reused PID) is never treated as ours.
	if gone := Watch(os.Getpid(), os.Getpid(), "Thu Jan  1 00:00:00 1970", 50*time.Millisecond); !isClosed(gone.Done(), time.Second) {
		t.Fatal("watch of an unrelated process should report done")
	}
}

func isClosed(ch <-chan struct{}, within time.Duration) bool {
	select {
	case <-ch:
		return true
	case <-time.After(within):
		return false
	}
}

func TestLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "orchestrator.lock")
	release, err := Lock(path)
	if err != nil {
		t.Fatal(err)
	}
	// flock locks belong to the open file description, so a second open in the
	// same process conflicts just like another process would.
	if _, err := Lock(path); !errors.Is(err, ErrLocked) {
		t.Fatalf("second lock: %v", err)
	}
	release()
	release2, err := Lock(path)
	if err != nil {
		t.Fatalf("after release: %v", err)
	}
	release2()
}
