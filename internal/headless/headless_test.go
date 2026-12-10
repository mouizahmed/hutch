package headless

import (
	"encoding/json"
	"testing"
)

func TestParseClaudeStreamJSON(t *testing.T) {
	lines := []string{
		`{"type":"system","subtype":"init","session_id":"sess-claude-1","model":"claude-sonnet-4-5"}`,
		`{"type":"assistant","session_id":"sess-claude-1","message":{"id":"msg_1","role":"assistant","content":[{"type":"thinking","thinking":"Inspecting repo"},{"type":"text","text":"Let me check the files."},{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"ls -la"}}]}}`,
		`{"type":"user","session_id":"sess-claude-1","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"go.mod\nmain.go","is_error":false}]}}`,
		`{"type":"user","session_id":"sess-claude-1","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_2","content":[{"type":"text","text":"permission denied"}],"is_error":true}]}}`,
		`{"type":"result","subtype":"success","is_error":false,"result":"All done.","session_id":"sess-claude-1","total_cost_usd":0.042,"usage":{"input_tokens":1200,"output_tokens":300,"cache_read_input_tokens":800}}`,
		`{"type":"rate_limit_event","status":"ok"}`,
		`not valid json at all`,
	}

	var got []Event
	for _, line := range lines {
		got = append(got, ParseLine("claude-stream-json", []byte(line))...)
	}

	if len(got) != 9 {
		t.Fatalf("got %d events, want 9: %+v", len(got), got)
	}

	// 0: session
	if got[0].Type != EventSession || got[0].SessionID != "sess-claude-1" {
		t.Errorf("event 0 = %+v, want EventSession sess-claude-1", got[0])
	}
	// 1: thinking
	if got[1].Type != EventThinking || got[1].Text != "Inspecting repo" {
		t.Errorf("event 1 = %+v, want EventThinking", got[1])
	}
	// 2: text
	if got[2].Type != EventText || got[2].Text != "Let me check the files." {
		t.Errorf("event 2 = %+v, want EventText", got[2])
	}
	// 3: tool_use
	if got[3].Type != EventToolUse || got[3].ToolID != "toolu_1" || got[3].ToolName != "Bash" || string(got[3].ToolInput) != `{"command":"ls -la"}` {
		t.Errorf("event 3 = %+v, want EventToolUse Bash", got[3])
	}
	// 4: tool_result (string content)
	if got[4].Type != EventToolResult || got[4].ToolID != "toolu_1" || got[4].ToolOutput != "go.mod\nmain.go" || got[4].IsError {
		t.Errorf("event 4 = %+v, want EventToolResult toolu_1", got[4])
	}
	// 5: tool_result (array content, error)
	if got[5].Type != EventToolResult || got[5].ToolID != "toolu_2" || got[5].ToolOutput != "permission denied" || !got[5].IsError {
		t.Errorf("event 5 = %+v, want EventToolResult toolu_2 error", got[5])
	}
	// 6: result
	if got[6].Type != EventResult || got[6].SessionID != "sess-claude-1" || got[6].Text != "All done." || got[6].IsError {
		t.Errorf("event 6 = %+v, want EventResult", got[6])
	}
	if got[6].Usage == nil || got[6].Usage.InputTokens != 1200 || got[6].Usage.OutputTokens != 300 || got[6].Usage.CacheRead != 800 || got[6].Usage.CostUSD != 0.042 {
		t.Errorf("event 6 usage = %+v, want 1200/300/800/0.042", got[6].Usage)
	}
	// 7: unrecognized valid JSON preserves Raw
	if got[7].Type != EventText || len(got[7].Raw) == 0 || got[7].Text != "" {
		t.Errorf("event 7 = %+v, want EventText with Raw only", got[7])
	}
	// 8: non-JSON fallback
	if got[8].Type != EventText || got[8].Text != "not valid json at all" {
		t.Errorf("event 8 = %+v, want plain-text fallback", got[8])
	}
}

func TestParseCodexJSONL(t *testing.T) {
	lines := []string{
		`{"type":"thread.started","thread_id":"thr-codex-1"}`,
		`{"type":"item.completed","item":{"id":"item_1","type":"reasoning","text":"Checking git status"}}`,
		`{"type":"item.started","item":{"id":"item_2","type":"command_execution","command":"git status","aggregated_output":"","status":"in_progress"}}`,
		`{"type":"item.completed","item":{"id":"item_2","type":"command_execution","command":"git status","aggregated_output":"fatal: not a git repo\n","exit_code":128,"status":"failed"}}`,
		`{"type":"item.completed","item":{"id":"item_3","type":"mcp_tool_call","server":"github","tool":"get_issue","arguments":{"number":7},"result":"ok","status":"completed"}}`,
		`{"type":"item.completed","item":{"id":"item_4","type":"file_change","changes":[{"path":"foo.go","kind":"update"}],"status":"completed"}}`,
		`{"type":"item.completed","item":{"id":"item_5","type":"agent_message","text":"Finished investigating."}}`,
		`{"type":"turn.completed","usage":{"input_tokens":500,"cached_input_tokens":400,"output_tokens":50}}`,
		`{"type":"turn.failed","error":{"message":"context window exceeded"}}`,
		`{"type":"error","message":"connection reset"}`,
		`plain warning line`,
	}

	var got []Event
	for _, line := range lines {
		got = append(got, ParseLine("codex-jsonl", []byte(line))...)
	}

	// Expected sequence:
	// 0: session
	// 1: thinking
	// 2: tool_use (item.started command_execution)
	// 3: tool_use (item.completed command_execution)
	// 4: tool_result (item.completed command_execution, exit 128, is_error=true)
	// 5: tool_use (mcp_tool_call)
	// 6: tool_result (mcp_tool_call)
	// 7: tool_use (file_change)
	// 8: tool_result (file_change)
	// 9: text (agent_message)
	// 10: result (turn.completed)
	// 11: error (turn.failed)
	// 12: error (error)
	// 13: text (plain fallback)
	if len(got) != 14 {
		t.Fatalf("got %d events, want 14: %+v", len(got), got)
	}

	if got[0].Type != EventSession || got[0].SessionID != "thr-codex-1" {
		t.Errorf("event 0 = %+v", got[0])
	}
	if got[1].Type != EventThinking || got[1].Text != "Checking git status" {
		t.Errorf("event 1 = %+v", got[1])
	}
	if got[2].Type != EventToolUse || got[2].ToolName != "command_execution" || got[2].ToolID != "item_2" {
		t.Errorf("event 2 = %+v", got[2])
	}
	if got[4].Type != EventToolResult || !got[4].IsError || got[4].ExitCode == nil || *got[4].ExitCode != 128 || got[4].ToolOutput != "fatal: not a git repo\n" {
		t.Errorf("event 4 = %+v", got[4])
	}
	if got[5].Type != EventToolUse || got[5].ToolName != "github.get_issue" || string(got[5].ToolInput) != `{"number":7}` {
		t.Errorf("event 5 = %+v", got[5])
	}
	if got[6].Type != EventToolResult || got[6].ToolOutput != "ok" || got[6].IsError {
		t.Errorf("event 6 = %+v", got[6])
	}
	if got[7].Type != EventToolUse || got[7].ToolName != "file_change" {
		t.Errorf("event 7 = %+v", got[7])
	}
	if got[8].Type != EventToolResult || got[8].ToolOutput != "update foo.go" || got[8].IsError {
		t.Errorf("event 8 = %+v", got[8])
	}
	if got[9].Type != EventText || got[9].Text != "Finished investigating." {
		t.Errorf("event 9 = %+v", got[9])
	}
	if got[10].Type != EventResult || got[10].Usage == nil || got[10].Usage.InputTokens != 500 || got[10].Usage.CacheRead != 400 || got[10].Usage.OutputTokens != 50 {
		t.Errorf("event 10 = %+v", got[10])
	}
	if got[11].Type != EventError || !got[11].IsError || got[11].Text != "context window exceeded" {
		t.Errorf("event 11 = %+v", got[11])
	}
	if got[12].Type != EventError || !got[12].IsError || got[12].Text != "connection reset" {
		t.Errorf("event 12 = %+v", got[12])
	}
	if got[13].Type != EventText || got[13].Text != "plain warning line" {
		t.Errorf("event 13 = %+v", got[13])
	}
}

func TestParseOpenCodeJSON(t *testing.T) {
	lines := []string{
		`{"type":"step_start","sessionID":"ses-oc-1","part":{"id":"prt_0","type":"step-start"}}`,
		`{"type":"text","sessionID":"ses-oc-1","part":{"id":"prt_1","type":"text","text":"Hello from OpenCode"}}`,
		`{"type":"tool_use","sessionID":"ses-oc-1","part":{"id":"prt_2","type":"tool","callID":"call_1","tool":"bash","state":{"status":"completed","input":{"command":"pwd"},"output":"/workspace\n"}}}`,
		`{"type":"tool","sessionID":"ses-oc-1","part":{"id":"prt_3","type":"tool","callID":"call_2","tool":"read","state":{"status":"error","input":{"path":"/missing"},"error":"file not found"}}}`,
		`{"type":"step_finish","sessionID":"ses-oc-1","part":{"id":"prt_4","type":"step-finish","cost":0.015,"tokens":{"input":200,"output":75,"cache":{"read":50,"write":10}}}}`,
		`{"type":"error","sessionID":"ses-oc-1","error":{"name":"APIError","data":{"message":"rate limited"}}}`,
		`non-json output`,
	}

	var got []Event
	for _, line := range lines {
		got = append(got, ParseLine("opencode-json", []byte(line))...)
	}

	if len(got) != 9 {
		t.Fatalf("got %d events, want 9: %+v", len(got), got)
	}

	if got[0].Type != EventSession || got[0].SessionID != "ses-oc-1" {
		t.Errorf("event 0 = %+v", got[0])
	}
	if got[1].Type != EventText || got[1].SessionID != "ses-oc-1" || got[1].Text != "Hello from OpenCode" {
		t.Errorf("event 1 = %+v", got[1])
	}
	if got[2].Type != EventToolUse || got[2].ToolID != "call_1" || got[2].ToolName != "bash" || string(got[2].ToolInput) != `{"command":"pwd"}` {
		t.Errorf("event 2 = %+v", got[2])
	}
	if got[3].Type != EventToolResult || got[3].ToolID != "call_1" || got[3].ToolOutput != "/workspace\n" || got[3].IsError {
		t.Errorf("event 3 = %+v", got[3])
	}
	if got[4].Type != EventToolUse || got[4].ToolID != "call_2" || got[4].ToolName != "read" {
		t.Errorf("event 4 = %+v", got[4])
	}
	if got[5].Type != EventToolResult || got[5].ToolID != "call_2" || got[5].ToolOutput != "file not found" || !got[5].IsError {
		t.Errorf("event 5 = %+v", got[5])
	}
	if got[6].Type != EventResult || got[6].SessionID != "ses-oc-1" || got[6].Usage == nil || got[6].Usage.InputTokens != 200 || got[6].Usage.OutputTokens != 75 || got[6].Usage.CacheRead != 50 || got[6].Usage.CostUSD != 0.015 {
		t.Errorf("event 6 = %+v", got[6])
	}
	if got[7].Type != EventError || got[7].SessionID != "ses-oc-1" || !got[7].IsError || got[7].Text != "rate limited" {
		t.Errorf("event 7 = %+v", got[7])
	}
	if got[8].Type != EventText || got[8].Text != "non-json output" {
		t.Errorf("event 8 = %+v", got[8])
	}
}

func TestParsePlainAndEmpty(t *testing.T) {
	if got := ParseLine("", []byte("   \r\n\t ")); got != nil {
		t.Errorf("blank line got %+v, want nil", got)
	}
	got := ParseLine("", []byte("  hello world  \r\n"))
	if len(got) != 1 || got[0].Type != EventText || got[0].Text != "hello world" {
		t.Errorf("plain line got %+v", got)
	}
}

func TestLineScannerChunkedAndFlush(t *testing.T) {
	stream := "{\"type\":\"system\",\"subtype\":\"init\",\"session_id\":\"s1\"}\n" +
		"   \n" +
		"{\"type\":\"assistant\",\"session_id\":\"s1\",\"message\":{\"content\":[{\"type\":\"text\",\"text\":\"hello\"}]}}\n" +
		"{\"type\":\"result\",\"session_id\":\"s1\",\"result\":\"done\"}" // no trailing newline

	scanner := NewLineScanner("claude-stream-json")

	// Feed arbitrary small chunks that split right in the middle of JSON lines.
	var got []Event
	chunkSizes := []int{7, 13, 19, 5, 31, 11, 23, 17, 100}
	pos := 0
	for i := 0; pos < len(stream); i++ {
		n := chunkSizes[i%len(chunkSizes)]
		end := pos + n
		if end > len(stream) {
			end = len(stream)
		}
		got = append(got, scanner.Write([]byte(stream[pos:end]))...)
		pos = end
	}

	// Before Flush, only the 2 newline-terminated JSON lines should have been parsed.
	if len(got) != 2 {
		t.Fatalf("before Flush: got %d events, want 2: %+v", len(got), got)
	}

	flushed := scanner.Flush()
	if len(flushed) != 1 || flushed[0].Type != EventResult || flushed[0].Text != "done" {
		t.Fatalf("Flush = %+v, want single EventResult", flushed)
	}
	got = append(got, flushed...)

	// Second Flush should be a no-op.
	if extra := scanner.Flush(); extra != nil {
		t.Fatalf("second Flush = %+v, want nil", extra)
	}

	if got[0].Type != EventSession || got[0].SessionID != "s1" {
		t.Errorf("event 0 = %+v", got[0])
	}
	if got[1].Type != EventText || got[1].Text != "hello" {
		t.Errorf("event 1 = %+v", got[1])
	}

	// Verify Event JSON round-trip serialization.
	b, err := json.Marshal(got[2])
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	var decoded Event
	if err := json.Unmarshal(b, &decoded); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if decoded.Type != EventResult || decoded.SessionID != "s1" || decoded.Text != "done" {
		t.Errorf("round-trip decoded = %+v", decoded)
	}
}

// OpenCode 2's run --format json, trimmed from a real run: the call id is the
// tool part's id, and the shell tool is "shell".
func TestParseOpenCode2JSON(t *testing.T) {
	lines := []string{
		`{"type":"step_start","timestamp":1796899960453,"sessionID":"ses_2","part":{"id":"prt_0","sessionID":"ses_2","messageID":"msg_1","type":"step-start"}}`,
		`{"type":"tool_use","timestamp":1796899960792,"sessionID":"ses_2","part":{"partID":"prt_1","sessionID":"ses_2","messageID":"msg_1","type":"tool","id":"call_0db9","tool":"shell","state":{"status":"completed","input":{"command":"echo hi"},"output":"hi\n","title":"shell","time":{"start":1796899960703,"end":1796899960792}}}}`,
		`{"type":"text","timestamp":1796899961318,"sessionID":"ses_2","part":{"id":"prt_2","sessionID":"ses_2","messageID":"msg_2","type":"text","text":"ok","time":{"start":1796899961317,"end":1796899961318}}}`,
		`{"type":"step_finish","timestamp":1796899961320,"sessionID":"ses_2","part":{"id":"prt_3","sessionID":"ses_2","messageID":"msg_2","type":"step-finish","reason":"stop","cost":0,"tokens":{"input":130,"output":2,"reasoning":0,"cache":{"read":14720,"write":0}}}}`,
	}
	var got []Event
	for _, line := range lines {
		got = append(got, ParseLine("opencode-json", []byte(line))...)
	}
	if len(got) != 5 || got[0].Type != EventSession || got[0].SessionID != "ses_2" ||
		got[1].Type != EventToolUse || got[1].ToolID != "call_0db9" || got[1].ToolName != "shell" || string(got[1].ToolInput) != `{"command":"echo hi"}` ||
		got[2].Type != EventToolResult || got[2].ToolOutput != "hi\n" ||
		got[3].Type != EventText || got[3].Text != "ok" ||
		got[4].Type != EventResult || got[4].Usage == nil || got[4].Usage.InputTokens != 130 || got[4].Usage.CacheRead != 14720 {
		t.Fatalf("events = %+v", got)
	}
}

// Lines pi 1.9.0's --mode json printed, trimmed: a bash call, then an answer.
func TestParsePiJSON(t *testing.T) {
	lines := []string{
		`{"type":"session","version":3,"id":"01a26029-a9d3-706f-bbba-8855e7e67e92","timestamp":"2026-12-10T13:34:32.916Z","cwd":"/workspace"}`,
		`{"type":"agent_start"}`,
		`{"type":"message_update","usage":{"input":10,"output":5},"assistantMessageEvent":{"type":"text_delta","contentIndex":0,"delta":"PONG"}}`,
		`{"type":"message_end","message":{"role":"user","content":[{"type":"text","text":"TOOL please"}],"timestamp":1796909672916}}`,
		`{"type":"message_end","message":{"role":"assistant","content":[{"type":"toolCall","id":"toolu_01","name":"bash","arguments":{"command":"echo hi"}}],"stopReason":"toolUse","usage":{"input":10,"output":7,"cacheRead":0,"cost":{"total":0.00009}}}}`,
		`{"type":"tool_execution_end","toolCallId":"toolu_01","toolName":"bash","result":{"content":[{"type":"text","text":"hi\n"}],"structuredContent":{"output":"hi\n","truncated":false,"exit_code":0,"wall_time_seconds":0}},"isError":false,"durationMs":4}`,
		`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"PONG turn 2"}],"stopReason":"stop","usage":{"input":10,"output":5,"cacheRead":0,"cost":{"total":0.00007}}}}`,
		`{"type":"agent_end","messages":[{"role":"assistant","content":[{"type":"toolCall","id":"toolu_01","name":"bash","arguments":{"command":"echo hi"}}],"stopReason":"toolUse","usage":{"input":10,"output":7,"cacheRead":0,"cost":{"total":0.00009}}},{"role":"assistant","content":[{"type":"text","text":"PONG turn 2"}],"stopReason":"stop","usage":{"input":10,"output":5,"cacheRead":0,"cost":{"total":0.00007}}}],"willRetry":false}`,
		`{"type":"agent_settled","aborted":false}`,
	}
	var got []Event
	for _, line := range lines {
		got = append(got, ParseLine("pi-json", []byte(line))...)
	}
	if len(got) != 5 || got[0].Type != EventSession || got[0].SessionID != "01a26029-a9d3-706f-bbba-8855e7e67e92" ||
		got[1].Type != EventToolUse || got[1].ToolID != "toolu_01" || got[1].ToolName != "bash" || string(got[1].ToolInput) != `{"command":"echo hi"}` ||
		got[2].Type != EventToolResult || got[2].ToolID != "toolu_01" || got[2].ToolOutput != "hi\n" || got[2].IsError ||
		got[3].Type != EventText || got[3].Text != "PONG turn 2" ||
		got[4].Type != EventResult || got[4].IsError || got[4].Usage == nil || got[4].Usage.InputTokens != 20 || got[4].Usage.OutputTokens != 12 {
		t.Fatalf("events = %+v", got)
	}

	// pi 1.10+ emits system messages with string content (not a block array),
	// and exits 0 when the provider refuses; only the final attempt is the outcome.
	sysStart := ParseLine("pi-json", []byte(`{"type":"message_start","message":{"role":"system","content":""}}`))
	sysEnd := ParseLine("pi-json", []byte(`{"type":"message_end","message":{"role":"system","content":""}}`))
	retry := ParseLine("pi-json", []byte(`{"type":"agent_end","messages":[{"role":"system","content":""},{"role":"assistant","content":[],"stopReason":"error","errorMessage":"529 overloaded"}],"willRetry":true}`))
	failed := ParseLine("pi-json", []byte(`{"type":"agent_end","messages":[{"role":"system","content":""},{"role":"assistant","content":[],"stopReason":"error","errorMessage":"401 invalid x-api-key"}],"willRetry":false}`))
	if len(sysStart) != 0 || len(sysEnd) != 0 || len(retry) != 0 || len(failed) != 2 || failed[0].Type != EventError || failed[0].Text != "401 invalid x-api-key" ||
		failed[1].Type != EventResult || !failed[1].IsError {
		t.Fatalf("sysStart = %+v, sysEnd = %+v, retry = %+v, failed = %+v", sysStart, sysEnd, retry, failed)
	}
}

func TestParseAgyJSON(t *testing.T) {
	ok := ParseLine("agy-json", []byte(`{"conversation_id":"c-1","status":"SUCCESS","response":"hi","error":"","num_turns":1,"usage":{"input_tokens":10,"output_tokens":2}}`))
	if len(ok) != 2 || ok[0].Type != EventSession || ok[0].SessionID != "c-1" || ok[1].Type != EventResult || ok[1].Text != "hi" || ok[1].IsError || ok[1].Usage.InputTokens != 10 {
		t.Errorf("success = %+v", ok)
	}
	failed := ParseLine("agy-json", []byte(`{"conversation_id":"c-2","status":"ERROR","response":"","error":"Individual quota reached.","usage":{"input_tokens":0}}`))
	if len(failed) != 3 || failed[1].Type != EventError || failed[1].Text != "Individual quota reached." || failed[2].Type != EventResult || !failed[2].IsError {
		t.Errorf("error = %+v", failed)
	}
	if got := ParseLine("agy-json", []byte("plain text")); len(got) != 1 || got[0].Type != EventText {
		t.Errorf("plain = %+v", got)
	}
}
