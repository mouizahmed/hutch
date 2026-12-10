// Package headless normalizes structured JSONL output from headless agent runs
// (Claude Code, Codex, OpenCode, pi, or plain-text fallback) into a uniform stream
// of typed events.
package headless

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

type EventType string

const (
	EventSession    EventType = "session"
	EventText       EventType = "text"
	EventThinking   EventType = "thinking"
	EventToolUse    EventType = "tool_use"
	EventToolResult EventType = "tool_result"
	EventResult     EventType = "result"
	EventError      EventType = "error"
	EventStderr     EventType = "stderr"
	EventExit       EventType = "exit"
)

type Usage struct {
	InputTokens  int64   `json:"input_tokens,omitempty"`
	OutputTokens int64   `json:"output_tokens,omitempty"`
	CacheRead    int64   `json:"cache_read,omitempty"`
	CostUSD      float64 `json:"cost_usd,omitempty"`
}

type Event struct {
	Type       EventType       `json:"type"`
	SessionID  string          `json:"session_id,omitempty"`
	Text       string          `json:"text,omitempty"`
	ToolName   string          `json:"tool_name,omitempty"`
	ToolID     string          `json:"tool_id,omitempty"`
	ToolInput  json.RawMessage `json:"tool_input,omitempty"`
	ToolOutput string          `json:"tool_output,omitempty"`
	IsError    bool            `json:"is_error,omitempty"`
	ExitCode   *int            `json:"exit_code,omitempty"`
	Usage      *Usage          `json:"usage,omitempty"`
	Raw        json.RawMessage `json:"raw,omitempty"`
}

// ParseLine parses a single line of agent output according to format
// ("claude-stream-json", "codex-jsonl", "opencode-json", "pi-json", or "" for
// plain text).
// Blank lines return nil.
func ParseLine(format string, line []byte) []Event {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 {
		return nil
	}
	switch format {
	case "agy-json":
		return parseAgyResult(trimmed)
	case "claude-stream-json":
		return parseClaudeLine(trimmed)
	case "codex-jsonl":
		return parseCodexLine(trimmed)
	case "opencode-json":
		return parseOpenCodeLine(trimmed)
	case "pi-json":
		return parsePiLine(trimmed)
	default:
		return []Event{{Type: EventText, Text: string(trimmed)}}
	}
}

// LineScanner buffers arbitrary stdout chunks across frame boundaries, splits
// on '\n', and parses each complete line using ParseLine.
type LineScanner struct {
	format string
	buf    []byte
}

// NewLineScanner creates a LineScanner for the given headless output format.
func NewLineScanner(format string) *LineScanner {
	return &LineScanner{format: format}
}

// Write appends chunk to the internal buffer and returns all events parsed from
// complete newline-terminated lines.
func (s *LineScanner) Write(chunk []byte) []Event {
	if len(chunk) == 0 {
		return nil
	}
	s.buf = append(s.buf, chunk...)
	var events []Event
	for {
		idx := bytes.IndexByte(s.buf, '\n')
		if idx < 0 {
			break
		}
		line := s.buf[:idx]
		events = append(events, ParseLine(s.format, line)...)
		s.buf = s.buf[idx+1:]
	}
	if len(s.buf) == 0 {
		s.buf = s.buf[:0]
	} else if cap(s.buf) > 4096 && len(s.buf)*4 < cap(s.buf) {
		compact := make([]byte, len(s.buf))
		copy(compact, s.buf)
		s.buf = compact
	}
	return events
}

// Flush parses any remaining buffered partial line and resets the buffer.
func (s *LineScanner) Flush() []Event {
	if len(s.buf) == 0 {
		return nil
	}
	line := s.buf
	s.buf = nil
	return ParseLine(s.format, line)
}

func cloneRaw(b []byte) json.RawMessage {
	if len(b) == 0 {
		return nil
	}
	out := make(json.RawMessage, len(b))
	copy(out, b)
	return out
}

func parseJSONObject(trimmed []byte, dst any) bool {
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return false
	}
	return json.Unmarshal(trimmed, dst) == nil
}

// stringifyContent converts a JSON value (string, array of content blocks, or
// arbitrary JSON) into a human-readable string.
func stringifyContent(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	var s string
	if json.Unmarshal(trimmed, &s) == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(trimmed, &blocks) == nil {
		var parts []string
		for _, b := range blocks {
			if b.Text != "" {
				parts = append(parts, b.Text)
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "\n")
		}
	}
	return string(trimmed)
}

// Print mode emits one JSON result for the turn, including on a timeout.
func parseAgyResult(line []byte) []Event {
	var result struct {
		ID       string `json:"conversation_id"`
		Response string `json:"response"`
		Error    string `json:"error"`
		Status   string `json:"status"`
		Usage    *Usage `json:"usage"`
	}
	if !parseJSONObject(line, &result) || result.Status == "" {
		return []Event{{Type: EventText, Text: string(line)}}
	}
	var events []Event
	if result.ID != "" {
		events = append(events, Event{Type: EventSession, SessionID: result.ID})
	}
	if result.Error != "" {
		events = append(events, Event{Type: EventError, Text: result.Error, IsError: true, SessionID: result.ID})
	}
	return append(events, Event{Type: EventResult, SessionID: result.ID, Text: result.Response, Usage: result.Usage, IsError: result.Status != "SUCCESS", Raw: cloneRaw(line)})
}

// --- claude-stream-json ---

type claudeLine struct {
	Type         string         `json:"type"`
	Subtype      string         `json:"subtype"`
	SessionID    string         `json:"session_id"`
	IsError      bool           `json:"is_error"`
	Result       string         `json:"result"`
	TotalCostUSD float64        `json:"total_cost_usd"`
	Message      *claudeMessage `json:"message"`
	Usage        *claudeUsage   `json:"usage"`
}

type claudeMessage struct {
	Content []claudeBlock `json:"content"`
}

type claudeBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
}

type claudeUsage struct {
	InputTokens          int64 `json:"input_tokens"`
	OutputTokens         int64 `json:"output_tokens"`
	CacheReadInputTokens int64 `json:"cache_read_input_tokens"`
}

func parseClaudeLine(trimmed []byte) []Event {
	var msg claudeLine
	if !parseJSONObject(trimmed, &msg) {
		return []Event{{Type: EventText, Text: string(trimmed)}}
	}
	raw := cloneRaw(trimmed)

	switch msg.Type {
	case "system":
		if msg.Subtype == "init" && msg.SessionID != "" {
			return []Event{{
				Type:      EventSession,
				SessionID: msg.SessionID,
				Raw:       raw,
			}}
		}
		return []Event{{Type: EventText, SessionID: msg.SessionID, Raw: raw}}

	case "assistant":
		if msg.Message == nil {
			return nil
		}
		var events []Event
		for _, b := range msg.Message.Content {
			switch b.Type {
			case "text":
				events = append(events, Event{
					Type:      EventText,
					SessionID: msg.SessionID,
					Text:      b.Text,
				})
			case "thinking":
				text := b.Thinking
				if text == "" {
					text = b.Text
				}
				events = append(events, Event{
					Type:      EventThinking,
					SessionID: msg.SessionID,
					Text:      text,
				})
			case "tool_use":
				events = append(events, Event{
					Type:      EventToolUse,
					SessionID: msg.SessionID,
					ToolID:    b.ID,
					ToolName:  b.Name,
					ToolInput: cloneRaw(b.Input),
				})
			}
		}
		return events

	case "user":
		if msg.Message == nil {
			return nil
		}
		var events []Event
		for _, b := range msg.Message.Content {
			if b.Type == "tool_result" {
				events = append(events, Event{
					Type:       EventToolResult,
					SessionID:  msg.SessionID,
					ToolID:     b.ToolUseID,
					ToolOutput: stringifyContent(b.Content),
					IsError:    b.IsError,
				})
			}
		}
		return events

	case "result":
		var usage *Usage
		if msg.Usage != nil || msg.TotalCostUSD != 0 {
			u := &Usage{CostUSD: msg.TotalCostUSD}
			if msg.Usage != nil {
				u.InputTokens = msg.Usage.InputTokens
				u.OutputTokens = msg.Usage.OutputTokens
				u.CacheRead = msg.Usage.CacheReadInputTokens
			}
			usage = u
		}
		return []Event{{
			Type:      EventResult,
			SessionID: msg.SessionID,
			Text:      msg.Result,
			IsError:   msg.IsError,
			Usage:     usage,
			Raw:       raw,
		}}

	default:
		return []Event{{Type: EventText, SessionID: msg.SessionID, Raw: raw}}
	}
}

// --- codex-jsonl ---

type codexLine struct {
	Type     string          `json:"type"`
	ThreadID string          `json:"thread_id"`
	Message  string          `json:"message"`
	Item     *codexItem      `json:"item"`
	Usage    *codexUsage     `json:"usage"`
	Error    json.RawMessage `json:"error"`
}

type codexItem struct {
	ID               string          `json:"id"`
	Type             string          `json:"type"`
	Text             string          `json:"text"`
	Status           string          `json:"status"`
	Command          string          `json:"command"`
	AggregatedOutput string          `json:"aggregated_output"`
	ExitCode         *int            `json:"exit_code"`
	Server           string          `json:"server"`
	Tool             string          `json:"tool"`
	Arguments        json.RawMessage `json:"arguments"`
	Result           json.RawMessage `json:"result"`
	Error            json.RawMessage `json:"error"`
	Changes          json.RawMessage `json:"changes"`
}

type codexUsage struct {
	InputTokens       int64 `json:"input_tokens"`
	CachedInputTokens int64 `json:"cached_input_tokens"`
	OutputTokens      int64 `json:"output_tokens"`
}

func extractErrorMessage(message string, rawErr json.RawMessage) string {
	if message != "" {
		return message
	}
	trimmed := bytes.TrimSpace(rawErr)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	var s string
	if json.Unmarshal(trimmed, &s) == nil && s != "" {
		return s
	}
	var obj struct {
		Message string `json:"message"`
		Name    string `json:"name"`
		Data    *struct {
			Message string `json:"message"`
		} `json:"data"`
	}
	if json.Unmarshal(trimmed, &obj) == nil {
		if obj.Data != nil && obj.Data.Message != "" {
			return obj.Data.Message
		}
		if obj.Message != "" {
			return obj.Message
		}
		if obj.Name != "" {
			return obj.Name
		}
	}
	return string(trimmed)
}

func formatCodexFileChanges(raw json.RawMessage) string {
	var changes []struct {
		Path string `json:"path"`
		Kind string `json:"kind"`
	}
	if json.Unmarshal(raw, &changes) == nil && len(changes) > 0 {
		parts := make([]string, 0, len(changes))
		for _, c := range changes {
			if c.Kind != "" {
				parts = append(parts, fmt.Sprintf("%s %s", c.Kind, c.Path))
			} else if c.Path != "" {
				parts = append(parts, c.Path)
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "\n")
		}
	}
	return stringifyContent(raw)
}

func parseCodexLine(trimmed []byte) []Event {
	var msg codexLine
	if !parseJSONObject(trimmed, &msg) {
		return []Event{{Type: EventText, Text: string(trimmed)}}
	}
	raw := cloneRaw(trimmed)

	switch msg.Type {
	case "thread.started":
		return []Event{{
			Type:      EventSession,
			SessionID: msg.ThreadID,
			Raw:       raw,
		}}

	case "item.started", "item.completed":
		if msg.Item == nil {
			return nil
		}
		item := msg.Item
		completed := msg.Type == "item.completed"

		switch item.Type {
		case "agent_message":
			if item.Text == "" {
				return nil
			}
			return []Event{{Type: EventText, Text: item.Text}}

		case "reasoning":
			if item.Text == "" {
				return nil
			}
			return []Event{{Type: EventThinking, Text: item.Text}}

		case "command_execution":
			var events []Event
			if item.Command != "" || !completed {
				input, _ := json.Marshal(map[string]string{"command": item.Command})
				events = append(events, Event{
					Type:      EventToolUse,
					ToolID:    item.ID,
					ToolName:  "command_execution",
					ToolInput: input,
				})
			}
			if completed {
				isErr := (item.ExitCode != nil && *item.ExitCode != 0) || item.Status == "failed"
				events = append(events, Event{
					Type:       EventToolResult,
					ToolID:     item.ID,
					ToolName:   "command_execution",
					ToolOutput: item.AggregatedOutput,
					ExitCode:   item.ExitCode,
					IsError:    isErr,
				})
			}
			return events

		case "mcp_tool_call":
			toolName := item.Tool
			if item.Server != "" && toolName != "" {
				toolName = item.Server + "." + toolName
			} else if toolName == "" {
				toolName = "mcp_tool_call"
			}
			var events []Event
			if !completed || len(bytes.TrimSpace(item.Arguments)) > 0 || item.Tool != "" {
				events = append(events, Event{
					Type:      EventToolUse,
					ToolID:    item.ID,
					ToolName:  toolName,
					ToolInput: cloneRaw(item.Arguments),
				})
			}
			if completed {
				errText := extractErrorMessage("", item.Error)
				isErr := errText != "" || item.Status == "failed"
				output := stringifyContent(item.Result)
				if errText != "" {
					output = errText
				}
				events = append(events, Event{
					Type:       EventToolResult,
					ToolID:     item.ID,
					ToolName:   toolName,
					ToolOutput: output,
					IsError:    isErr,
				})
			}
			return events

		case "file_change":
			var events []Event
			events = append(events, Event{
				Type:      EventToolUse,
				ToolID:    item.ID,
				ToolName:  "file_change",
				ToolInput: cloneRaw(item.Changes),
			})
			if completed {
				events = append(events, Event{
					Type:       EventToolResult,
					ToolID:     item.ID,
					ToolName:   "file_change",
					ToolOutput: formatCodexFileChanges(item.Changes),
					IsError:    item.Status == "failed",
				})
			}
			return events

		default:
			return []Event{{Type: EventText, Raw: raw}}
		}

	case "turn.completed":
		var usage *Usage
		if msg.Usage != nil {
			usage = &Usage{
				InputTokens:  msg.Usage.InputTokens,
				OutputTokens: msg.Usage.OutputTokens,
				CacheRead:    msg.Usage.CachedInputTokens,
			}
		}
		return []Event{{
			Type:  EventResult,
			Usage: usage,
			Raw:   raw,
		}}

	case "turn.failed", "error":
		return []Event{{
			Type:    EventError,
			Text:    extractErrorMessage(msg.Message, msg.Error),
			IsError: true,
			Raw:     raw,
		}}

	default:
		return []Event{{Type: EventText, Raw: raw}}
	}
}

// --- opencode-json ---

type openCodeLine struct {
	Type      string          `json:"type"`
	SessionID string          `json:"sessionID"`
	Text      string          `json:"text"`
	Message   string          `json:"message"`
	Cost      float64         `json:"cost"`
	Part      *openCodePart   `json:"part"`
	Usage     *openCodeUsage  `json:"usage"`
	Error     json.RawMessage `json:"error"`
}

type openCodePart struct {
	ID     string          `json:"id"`
	Type   string          `json:"type"`
	Text   string          `json:"text"`
	CallID string          `json:"callID"`
	Tool   string          `json:"tool"`
	Name   string          `json:"name"`
	Input  json.RawMessage `json:"input"`
	State  *openCodeState  `json:"state"`
	Cost   float64         `json:"cost"`
	Tokens *openCodeTokens `json:"tokens"`
}

type openCodeState struct {
	Status string          `json:"status"`
	Input  json.RawMessage `json:"input"`
	Output string          `json:"output"`
	Error  string          `json:"error"`
}

type openCodeTokens struct {
	Input  int64 `json:"input"`
	Output int64 `json:"output"`
	Cache  *struct {
		Read  int64 `json:"read"`
		Write int64 `json:"write"`
	} `json:"cache"`
}

type openCodeUsage struct {
	InputTokens  int64   `json:"input_tokens"`
	OutputTokens int64   `json:"output_tokens"`
	CacheRead    int64   `json:"cache_read"`
	CostUSD      float64 `json:"cost_usd"`
}

func parseOpenCodeLine(trimmed []byte) []Event {
	var msg openCodeLine
	if !parseJSONObject(trimmed, &msg) {
		return []Event{{Type: EventText, Text: string(trimmed)}}
	}
	raw := cloneRaw(trimmed)

	switch msg.Type {
	case "step_start":
		if msg.SessionID != "" {
			return []Event{{
				Type:      EventSession,
				SessionID: msg.SessionID,
				Raw:       raw,
			}}
		}
		return []Event{{Type: EventText, Raw: raw}}

	case "text":
		text := msg.Text
		if msg.Part != nil && msg.Part.Text != "" {
			text = msg.Part.Text
		}
		return []Event{{
			Type:      EventText,
			SessionID: msg.SessionID,
			Text:      text,
		}}

	case "tool_use", "tool":
		var toolID, toolName string
		var toolInput json.RawMessage
		var state *openCodeState
		if msg.Part != nil {
			toolID = msg.Part.CallID
			if toolID == "" {
				toolID = msg.Part.ID
			}
			toolName = msg.Part.Tool
			if toolName == "" {
				toolName = msg.Part.Name
			}
			toolInput = msg.Part.Input
			state = msg.Part.State
			if state != nil && len(bytes.TrimSpace(state.Input)) > 0 {
				toolInput = state.Input
			}
		}
		events := []Event{{
			Type:      EventToolUse,
			SessionID: msg.SessionID,
			ToolID:    toolID,
			ToolName:  toolName,
			ToolInput: cloneRaw(toolInput),
		}}
		if state != nil && (state.Status == "completed" || state.Status == "error" || state.Output != "" || state.Error != "") {
			isErr := state.Status == "error" || state.Error != ""
			out := state.Output
			if state.Error != "" {
				out = state.Error
			}
			events = append(events, Event{
				Type:       EventToolResult,
				SessionID:  msg.SessionID,
				ToolID:     toolID,
				ToolName:   toolName,
				ToolOutput: out,
				IsError:    isErr,
			})
		}
		return events

	case "step_finish":
		var usage *Usage
		if msg.Part != nil && (msg.Part.Tokens != nil || msg.Part.Cost != 0) {
			u := &Usage{CostUSD: msg.Part.Cost}
			if msg.Part.Tokens != nil {
				u.InputTokens = msg.Part.Tokens.Input
				u.OutputTokens = msg.Part.Tokens.Output
				if msg.Part.Tokens.Cache != nil {
					u.CacheRead = msg.Part.Tokens.Cache.Read
				}
			}
			usage = u
		} else if msg.Usage != nil || msg.Cost != 0 {
			u := &Usage{CostUSD: msg.Cost}
			if msg.Usage != nil {
				u.InputTokens = msg.Usage.InputTokens
				u.OutputTokens = msg.Usage.OutputTokens
				u.CacheRead = msg.Usage.CacheRead
				if msg.Usage.CostUSD != 0 {
					u.CostUSD = msg.Usage.CostUSD
				}
			}
			usage = u
		}
		return []Event{{
			Type:      EventResult,
			SessionID: msg.SessionID,
			Usage:     usage,
			Raw:       raw,
		}}

	case "error":
		return []Event{{
			Type:      EventError,
			SessionID: msg.SessionID,
			Text:      extractErrorMessage(msg.Message, msg.Error),
			IsError:   true,
			Raw:       raw,
		}}

	default:
		return []Event{{
			Type:      EventText,
			SessionID: msg.SessionID,
			Raw:       raw,
		}}
	}
}

// --- pi-json ---

type piLine struct {
	Type       string        `json:"type"`
	ID         string        `json:"id"`
	Message    *piMessage    `json:"message"`
	Messages   []piMessage   `json:"messages"`
	WillRetry  bool          `json:"willRetry"`
	ToolCallID string        `json:"toolCallId"`
	ToolName   string        `json:"toolName"`
	Result     *piToolResult `json:"result"`
	IsError    bool          `json:"isError"`
}

type piMessage struct {
	Role         string          `json:"role"`
	Content      json.RawMessage `json:"content"`
	StopReason   string          `json:"stopReason"`
	ErrorMessage string          `json:"errorMessage"`
	Usage        *struct {
		Input     int64 `json:"input"`
		Output    int64 `json:"output"`
		CacheRead int64 `json:"cacheRead"`
		Cost      struct {
			Total float64 `json:"total"`
		} `json:"cost"`
	} `json:"usage"`
}

type piBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type piToolResult struct {
	Content json.RawMessage `json:"content"`
}

// parsePiLine reads pi's --mode json stream: completed messages (message_end),
// tool results, and agent_end for the run's outcome. Streaming deltas are
// skipped, since message_end repeats them whole.
func parsePiLine(trimmed []byte) []Event {
	var msg piLine
	if !parseJSONObject(trimmed, &msg) {
		return []Event{{Type: EventText, Text: string(trimmed)}}
	}
	switch msg.Type {
	case "session":
		return []Event{{Type: EventSession, SessionID: msg.ID, Raw: cloneRaw(trimmed)}}

	case "message_end":
		if msg.Message == nil || msg.Message.Role != "assistant" {
			return nil
		}
		var blocks []piBlock
		if err := json.Unmarshal(msg.Message.Content, &blocks); err != nil {
			if s := stringifyContent(msg.Message.Content); s != "" {
				return []Event{{Type: EventText, Text: s}}
			}
			return nil
		}
		var events []Event
		for _, b := range blocks {
			switch b.Type {
			case "text":
				events = append(events, Event{Type: EventText, Text: b.Text})
			case "thinking":
				events = append(events, Event{Type: EventThinking, Text: b.Thinking})
			case "toolCall":
				events = append(events, Event{Type: EventToolUse, ToolID: b.ID, ToolName: b.Name, ToolInput: cloneRaw(b.Arguments)})
			}
		}
		return events

	case "tool_execution_end":
		out := ""
		if msg.Result != nil {
			out = stringifyContent(msg.Result.Content)
		}
		return []Event{{Type: EventToolResult, ToolID: msg.ToolCallID, ToolName: msg.ToolName, ToolOutput: out, IsError: msg.IsError}}

	case "agent_end":
		// A failed attempt pi retries isn't the outcome.
		if msg.WillRetry {
			return nil
		}
		var usage *Usage
		var last *piMessage
		for i := range msg.Messages {
			m := &msg.Messages[i]
			if m.Role != "assistant" {
				continue
			}
			last = m
			if m.Usage != nil {
				if usage == nil {
					usage = &Usage{}
				}
				usage.InputTokens += m.Usage.Input
				usage.OutputTokens += m.Usage.Output
				usage.CacheRead += m.Usage.CacheRead
				usage.CostUSD += m.Usage.Cost.Total
			}
		}
		res := Event{Type: EventResult, Usage: usage, Raw: cloneRaw(trimmed)}
		// pi exits 0 when the provider fails; the error is on the message.
		if last != nil && (last.StopReason == "error" || last.StopReason == "aborted") {
			res.IsError = true
			text := last.ErrorMessage
			if text == "" {
				text = last.StopReason
			}
			return []Event{{Type: EventError, Text: text, IsError: true}, res}
		}
		return []Event{res}

	case "agent_start", "agent_settled", "turn_start", "turn_end", "message_start", "message_update",
		"tool_execution_start", "tool_execution_update":
		return nil

	default:
		return []Event{{Type: EventText, Raw: cloneRaw(trimmed)}}
	}
}
