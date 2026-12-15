// Package config loads orchestrator settings from environment variables.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// MaxWorkersLimit caps the number of concurrent tasks (each runs an agent).
const MaxWorkersLimit = 16

// Config holds runtime settings. Secrets (the API token) are kept out of String().
type Config struct {
	Home            string   // ORCH_HOME: root for data, logs and worktrees
	Listen          string   // ORCH_LISTEN
	APIToken        string   // ORCH_API_TOKEN (required)
	MaxWorkers      int      // ORCH_MAX_WORKERS: initial limit; the UI can change it (stored in the DB)
	AllowedRepoRoot []string // ORCH_ALLOWED_REPO_ROOTS (colon separated)
	AllowedOrigins  []string // ORCH_ALLOWED_ORIGINS (comma separated) for state-changing requests
	CookieSecure    bool     // ORCH_COOKIE_SECURE (default true; set false for plain-http local dev)

	ClaudeBin          string   // ORCH_CLAUDE_BIN
	GHBin              string   // ORCH_GH_BIN
	ClaudeModel        string   // ORCH_CLAUDE_MODEL (empty = CLI default)
	ClaudeAllowedTools []string // ORCH_CLAUDE_ALLOWED_TOOLS (comma separated)

	DefaultTimeout    time.Duration // ORCH_DEFAULT_TIMEOUT_SEC
	DefaultBudgetUSD  float64       // ORCH_DEFAULT_BUDGET_USD
	DefaultMaxIterate int           // ORCH_DEFAULT_MAX_ITERATIONS
	DefaultResearch   bool          // ORCH_DEFAULT_RESEARCH: run a read-only research phase first

	LogRetention time.Duration // ORCH_LOG_RETENTION_DAYS (default 30; 0 keeps logs forever)

	// TailscaleUsers may sign in through `tailscale serve` (Tailscale-User-Login
	// header). Empty disables header authentication. ORCH_TAILSCALE_USERS.
	TailscaleUsers []string
	// DetachOnShutdown leaves running agents alive on SIGTERM so the next start
	// adopts them (ORCH_SHUTDOWN_MODE=detach); "stop" (default) stops them.
	DetachOnShutdown bool
	// BackupKeep is how many daily database backups to keep (ORCH_BACKUP_KEEP,
	// default 7; 0 disables backups).
	BackupKeep int
}

const (
	maxLogRetentionDays = 36500
	maxLogRetention     = maxLogRetentionDays * 24 * time.Hour
)

// DataDir is where the SQLite database lives.
func (c *Config) DataDir() string { return filepath.Join(c.Home, "data") }

// DBPath is the SQLite database file.
func (c *Config) DBPath() string { return filepath.Join(c.DataDir(), "orchestrator.db") }

// LogsDir holds raw execution output.
func (c *Config) LogsDir() string { return filepath.Join(c.DataDir(), "logs") }

// BackupsDir holds daily database snapshots.
func (c *Config) BackupsDir() string { return filepath.Join(c.Home, "backups") }

// WorktreesDir holds one git worktree per task.
func (c *Config) WorktreesDir() string { return filepath.Join(c.Home, "worktrees") }

// Load reads the configuration from the environment.
func Load() (*Config, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("resolve home dir: %w", err)
	}

	c := &Config{
		Home:               env("ORCH_HOME", filepath.Join(home, "agent-orchestrator")),
		Listen:             env("ORCH_LISTEN", "127.0.0.1:8080"),
		APIToken:           os.Getenv("ORCH_API_TOKEN"),
		AllowedRepoRoot:    splitList(env("ORCH_ALLOWED_REPO_ROOTS", filepath.Join(home, "src")), ":"),
		AllowedOrigins:     splitList(env("ORCH_ALLOWED_ORIGINS", "http://localhost:3000,http://127.0.0.1:3000"), ","),
		ClaudeBin:          env("ORCH_CLAUDE_BIN", "claude"),
		GHBin:              env("ORCH_GH_BIN", "gh"),
		ClaudeModel:        os.Getenv("ORCH_CLAUDE_MODEL"),
		ClaudeAllowedTools: splitList(os.Getenv("ORCH_CLAUDE_ALLOWED_TOOLS"), ","),
		TailscaleUsers:     splitList(os.Getenv("ORCH_TAILSCALE_USERS"), ","),
	}

	var errs []error
	c.MaxWorkers, err = envInt("ORCH_MAX_WORKERS", 1)
	errs = append(errs, err)
	timeoutSec, err := envInt("ORCH_DEFAULT_TIMEOUT_SEC", 3600)
	errs = append(errs, err)
	c.DefaultTimeout = time.Duration(timeoutSec) * time.Second
	c.DefaultMaxIterate, err = envInt("ORCH_DEFAULT_MAX_ITERATIONS", 3)
	errs = append(errs, err)
	c.DefaultBudgetUSD, err = envFloat("ORCH_DEFAULT_BUDGET_USD", 5)
	errs = append(errs, err)
	c.DefaultResearch, err = envBool("ORCH_DEFAULT_RESEARCH", true)
	errs = append(errs, err)
	retentionDays, err := envInt("ORCH_LOG_RETENTION_DAYS", 30)
	errs = append(errs, err)
	// Clamp before converting: a huge value would overflow time.Duration and
	// wrap to a tiny retention that deletes almost everything.
	if retentionDays > maxLogRetentionDays {
		c.LogRetention = maxLogRetention + 1 // rejected by Validate
	} else {
		c.LogRetention = time.Duration(retentionDays) * 24 * time.Hour
	}
	c.CookieSecure, err = envBool("ORCH_COOKIE_SECURE", true)
	errs = append(errs, err)
	c.BackupKeep, err = envInt("ORCH_BACKUP_KEEP", 7)
	errs = append(errs, err)
	switch mode := env("ORCH_SHUTDOWN_MODE", "stop"); mode {
	case "stop":
	case "detach":
		c.DetachOnShutdown = true
	default:
		errs = append(errs, fmt.Errorf("ORCH_SHUTDOWN_MODE must be stop or detach, got %q", mode))
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return c, c.Validate()
}

// Validate checks invariants that would make the server unsafe or unusable.
func (c *Config) Validate() error {
	var errs []error
	if len(c.APIToken) < 16 {
		errs = append(errs, errors.New("ORCH_API_TOKEN must be set to at least 16 characters"))
	}
	if c.MaxWorkers < 1 || c.MaxWorkers > MaxWorkersLimit {
		errs = append(errs, fmt.Errorf("ORCH_MAX_WORKERS must be 1-%d", MaxWorkersLimit))
	}
	if !filepath.IsAbs(c.Home) {
		errs = append(errs, errors.New("ORCH_HOME must be an absolute path"))
	}
	if len(c.AllowedRepoRoot) == 0 {
		errs = append(errs, errors.New("ORCH_ALLOWED_REPO_ROOTS must not be empty"))
	}
	for _, r := range c.AllowedRepoRoot {
		if !filepath.IsAbs(r) {
			errs = append(errs, fmt.Errorf("ORCH_ALLOWED_REPO_ROOTS entry %q must be absolute", r))
		}
	}
	if c.DefaultTimeout <= 0 || c.DefaultBudgetUSD <= 0 || c.DefaultMaxIterate < 1 {
		errs = append(errs, errors.New("default limits must be positive"))
	}
	if c.BackupKeep < 0 || c.BackupKeep > 365 {
		errs = append(errs, errors.New("ORCH_BACKUP_KEEP must be between 0 and 365"))
	}
	if c.LogRetention < 0 || c.LogRetention > maxLogRetention {
		errs = append(errs, errors.New("ORCH_LOG_RETENTION_DAYS must be between 0 and 36500"))
	}
	return errors.Join(errs...)
}

func env(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return os.ExpandEnv(v)
	}
	return def
}

func envInt(key string, def int) (int, error) {
	v := os.Getenv(key)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", key, err)
	}
	return n, nil
}

func envFloat(key string, def float64) (float64, error) {
	v := os.Getenv(key)
	if v == "" {
		return def, nil
	}
	n, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", key, err)
	}
	return n, nil
}

func envBool(key string, def bool) (bool, error) {
	v := os.Getenv(key)
	if v == "" {
		return def, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("%s: %w", key, err)
	}
	return b, nil
}

func splitList(s, sep string) []string {
	var out []string
	for _, p := range strings.Split(s, sep) {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
