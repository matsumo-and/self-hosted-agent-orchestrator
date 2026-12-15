package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLogRetention(t *testing.T) {
	t.Setenv("ORCH_API_TOKEN", strings.Repeat("x", 16))
	for _, tc := range []struct {
		days string
		want time.Duration
		ok   bool
	}{
		{"", 30 * 24 * time.Hour, true},
		{"0", 0, true},
		{"36500", 36500 * 24 * time.Hour, true},
		{"213504", 0, false}, // would overflow time.Duration and wrap to minutes
		{"-1", 0, false},
	} {
		t.Setenv("ORCH_LOG_RETENTION_DAYS", tc.days)
		c, err := Load()
		if err == nil {
			err = c.Validate()
		}
		if tc.ok != (err == nil) || (tc.ok && c.LogRetention != tc.want) {
			t.Errorf("days=%q: retention %v err %v", tc.days, c.LogRetention, err)
		}
	}
}

func TestApplyEnvFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "orchestrator.env")
	content := "# comment\n\nexport ORCH_TEST_A=\"quoted value\"\nORCH_TEST_B=plain\nORCH_TEST_C='kept'\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ORCH_TEST_C", "from env")
	t.Setenv("ORCH_TEST_A", "")
	os.Unsetenv("ORCH_TEST_A")
	t.Setenv("ORCH_TEST_B", "")
	os.Unsetenv("ORCH_TEST_B")
	if err := ApplyEnvFile(path, true); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("ORCH_TEST_A") != "quoted value" || os.Getenv("ORCH_TEST_B") != "plain" || os.Getenv("ORCH_TEST_C") != "from env" {
		t.Fatalf("A=%q B=%q C=%q", os.Getenv("ORCH_TEST_A"), os.Getenv("ORCH_TEST_B"), os.Getenv("ORCH_TEST_C"))
	}

	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ApplyEnvFile(path, true); err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Fatalf("world-readable file must be refused: %v", err)
	}
	bad := filepath.Join(t.TempDir(), "bad.env")
	_ = os.WriteFile(bad, []byte("PATH=/evil\n"), 0o600)
	if err := ApplyEnvFile(bad, true); err == nil {
		t.Fatal("non-ORCH keys must be refused")
	}
	if err := ApplyEnvFile(filepath.Join(t.TempDir(), "missing"), false); err != nil {
		t.Fatalf("missing optional file: %v", err)
	}
	if err := ApplyEnvFile(filepath.Join(t.TempDir(), "missing"), true); err == nil {
		t.Fatal("missing required file must fail")
	}
}

func TestDefaultEnvFileFollowsHome(t *testing.T) {
	t.Setenv("ORCH_HOME", "/srv/orch")
	if got := DefaultEnvFile(); got != "/srv/orch/orchestrator.env" {
		t.Fatal(got)
	}
}

func TestEnvValue(t *testing.T) {
	for in, want := range map[string]string{
		"plain":                          "plain",
		"a,b  # comment":                 "a,b",
		"a#b":                            "a#b", // '#' inside a value is kept
		"# only a comment":               "",
		`"quoted # not a comment" # yes`: "quoted # not a comment",
		`'single'`:                       "single",
		"":                               "",
	} {
		if got, err := envValue(in); err != nil || got != want {
			t.Errorf("envValue(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{`"open`, `"a" b`} {
		if _, err := envValue(in); err == nil {
			t.Errorf("envValue(%q) must fail", in)
		}
	}
}

func TestShutdownModeAndBackup(t *testing.T) {
	t.Setenv("ORCH_API_TOKEN", strings.Repeat("x", 20))
	t.Setenv("ORCH_SHUTDOWN_MODE", "detach")
	t.Setenv("ORCH_BACKUP_KEEP", "3")
	c, err := Load()
	if err != nil || !c.DetachOnShutdown || c.BackupKeep != 3 {
		t.Fatalf("%v %+v", err, c)
	}
	t.Setenv("ORCH_SHUTDOWN_MODE", "kill")
	if _, err := Load(); err == nil {
		t.Fatal("unknown shutdown mode must fail")
	}
}
