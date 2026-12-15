package config

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// DefaultEnvFile is read at startup when ORCH_ENV_FILE is not set.
func DefaultEnvFile() string {
	if h := os.Getenv("ORCH_HOME"); h != "" {
		return filepath.Join(h, "orchestrator.env")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, "agent-orchestrator", "orchestrator.env")
}

// ApplyEnvFile sets ORCH_* variables from a KEY=VALUE file (blank lines,
// "#" comments, an optional "export " prefix and surrounding quotes are
// allowed) for keys the environment does not already set. It holds the API
// token, so it must not be readable by group or others. A missing file is not
// an error unless required.
func ApplyEnvFile(path string, required bool) error {
	f, err := os.Open(path) //nolint:gosec // G304: the path is the operator's own config file
	if errors.Is(err, os.ErrNotExist) && !required {
		return nil
	}
	if err != nil {
		return fmt.Errorf("env file: %w", err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return fmt.Errorf("env file: %w", err)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("env file %s is accessible by other users (mode %o); run chmod 600", path, fi.Mode().Perm())
	}
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val, ok := strings.Cut(strings.TrimPrefix(line, "export "), "=")
		key = strings.TrimSpace(key)
		if !ok || !strings.HasPrefix(key, "ORCH_") || strings.ContainsAny(key, " \t") {
			return fmt.Errorf("env file %s:%d: expected ORCH_NAME=value", path, n)
		}
		val, err := envValue(strings.TrimSpace(val))
		if err != nil {
			return fmt.Errorf("env file %s:%d: %w", path, n, err)
		}
		if _, set := os.LookupEnv(key); set {
			continue // the environment wins
		}
		if err := os.Setenv(key, val); err != nil {
			return err
		}
	}
	return sc.Err()
}

// envValue parses the value part of a line: a quoted string (optionally
// followed by a comment), or a bare value where " #" starts a comment, as in
// .env.example.
func envValue(v string) (string, error) {
	if v != "" && (v[0] == '"' || v[0] == '\'') {
		end := strings.IndexByte(v[1:], v[0])
		if end < 0 {
			return "", fmt.Errorf("unterminated quote")
		}
		rest := strings.TrimSpace(v[end+2:])
		if rest != "" && !strings.HasPrefix(rest, "#") {
			return "", fmt.Errorf("unexpected text after quoted value")
		}
		return v[1 : end+1], nil
	}
	if i := strings.Index(v, "#"); i == 0 {
		return "", nil
	} else if i > 0 && (v[i-1] == ' ' || v[i-1] == '\t') {
		v = strings.TrimSpace(v[:i])
	}
	return v, nil
}
