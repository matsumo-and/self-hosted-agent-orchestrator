package claudecode

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/runtime"
)

const maxToolContent = 4 << 10

type streamLine struct {
	Type     string          `json:"type"`
	Subtype  string          `json:"subtype"`
	Model    string          `json:"model"`
	CWD      string          `json:"cwd"`
	Version  string          `json:"claude_code_version"`
	ToolName string          `json:"tool_name"`
	Message  *streamMessage  `json:"message"`
	Result   json.RawMessage `json:"result"`

	IsError      bool     `json:"is_error"`
	TotalCostUSD float64  `json:"total_cost_usd"`
	SessionID    string   `json:"session_id"`
	NumTurns     int      `json:"num_turns"`
	Errors       []string `json:"errors"`
}

type streamMessage struct {
	Content []contentBlock `json:"content"`
}

type contentBlock struct {
	Type    string          `json:"type"`
	Text    string          `json:"text"`
	Name    string          `json:"name"`
	Input   json.RawMessage `json:"input"`
	Content json.RawMessage `json:"content"` // tool_result: string or [{type,text}]
	IsError bool            `json:"is_error"`
}

// resultEvent is the final "result" line of a run.
type resultEvent struct {
	Subtype      string
	IsError      bool
	TotalCostUSD float64
	SessionID    string
	Result       string
	Errors       []string
}

// parseLine converts one stream-json line into display events. The second
// return value is non-nil for the terminal "result" line.
// Unknown or malformed lines are passed through as "raw" so nothing is lost.
func parseLine(line []byte) ([]runtime.Event, *resultEvent) {
	trimmed := strings.TrimSpace(string(line))
	if trimmed == "" {
		return nil, nil
	}
	var l streamLine
	if err := json.Unmarshal([]byte(trimmed), &l); err != nil || l.Type == "" {
		return []runtime.Event{{Kind: "raw", Content: trimmed}}, nil
	}

	switch l.Type {
	case "system":
		switch l.Subtype {
		case "init":
			return []runtime.Event{{Kind: "system", Content: fmt.Sprintf("session %s started (model %s, claude-code %s)", l.SessionID, l.Model, l.Version)}}, nil
		case "permission_denied":
			return []runtime.Event{{Kind: "system", Content: "permission denied: " + l.ToolName}}, nil
		}
		return nil, nil
	case "assistant":
		var out []runtime.Event
		for _, b := range blocks(l.Message) {
			switch b.Type {
			case "text":
				if strings.TrimSpace(b.Text) != "" {
					out = append(out, runtime.Event{Kind: "text", Content: b.Text})
				}
			case "tool_use":
				out = append(out, runtime.Event{Kind: "tool_use", Content: b.Name + " " + truncate(string(b.Input), maxToolContent)})
			}
		}
		return out, nil
	case "user":
		var out []runtime.Event
		for _, b := range blocks(l.Message) {
			if b.Type != "tool_result" {
				continue
			}
			text := toolResultText(b.Content)
			if b.IsError {
				text = "[error] " + text
			}
			out = append(out, runtime.Event{Kind: "tool_result", Content: truncate(text, maxToolContent)})
		}
		return out, nil
	case "result":
		var text string
		_ = json.Unmarshal(l.Result, &text) // null on errors
		r := &resultEvent{Subtype: l.Subtype, IsError: l.IsError, TotalCostUSD: l.TotalCostUSD, SessionID: l.SessionID, Result: text, Errors: l.Errors}
		summary := fmt.Sprintf("%s (turns=%d, cost=$%.4f)", l.Subtype, l.NumTurns, l.TotalCostUSD)
		if text != "" {
			summary += "\n" + text
		}
		if len(l.Errors) > 0 {
			summary += "\n" + strings.Join(l.Errors, "\n")
		}
		return []runtime.Event{{Kind: "result", Content: summary}}, r
	}
	return nil, nil // stream_event, rate-limit notices, etc. are not shown
}

func blocks(m *streamMessage) []contentBlock {
	if m == nil {
		return nil
	}
	return m.Content
}

func toolResultText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) == nil {
		var b strings.Builder
		for _, p := range parts {
			if p.Type == "text" {
				b.WriteString(p.Text)
			} else {
				fmt.Fprintf(&b, "[%s]", p.Type)
			}
		}
		return b.String()
	}
	return string(raw)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "…"
}
