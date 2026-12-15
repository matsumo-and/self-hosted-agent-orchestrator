package config

import (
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
