/**
 * Tests for the Codex rollout timing parser and its bounded tail resolver.
 */
package codex

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/senna-lang/herdr-agent-usage/internal/core"
)

var timingBase = time.Date(2026, 9, 4, 12, 55, 0, 0, time.UTC)

// at is the ISO stamp offsetMs after timingBase; atMs is the same instant in unix ms.
func at(offsetMs int64) string {
	return timingBase.Add(time.Duration(offsetMs) * time.Millisecond).Format("2006-01-02T15:04:05.000Z")
}

func atMs(offsetMs int64) int64 {
	return timingBase.UnixMilli() + offsetMs
}

func rolloutLine(offsetMs int64, typ, payload string) string {
	return fmt.Sprintf(`{"timestamp":"%s","type":"%s","payload":%s}`, at(offsetMs), typ, payload)
}

func taskStarted(offsetMs int64, turnID string) string {
	return rolloutLine(offsetMs, "event_msg", `{"type":"task_started","turn_id":"`+turnID+`","started_at":1788526549,"model_context_window":258400}`)
}

func turnContext(offsetMs int64, turnID, model string) string {
	return rolloutLine(offsetMs, "turn_context", `{"turn_id":"`+turnID+`","cwd":"/repo","model":"`+model+`"}`)
}

func messageItem(offsetMs int64, role string) string {
	return rolloutLine(offsetMs, "response_item", `{"type":"message","role":"`+role+`","content":[{"type":"input_text","text":"x"}]}`)
}

func reasoningItem(offsetMs int64) string {
	return rolloutLine(offsetMs, "response_item", `{"type":"reasoning","summary":[],"encrypted_content":"gAAA"}`)
}

func toolCall(offsetMs int64, kind, callID string) string {
	return rolloutLine(offsetMs, "response_item", `{"type":"`+kind+`","status":"completed","call_id":"`+callID+`","name":"exec","input":"x"}`)
}

func toolOutput(offsetMs int64, kind, callID string) string {
	return rolloutLine(offsetMs, "response_item", `{"type":"`+kind+`","call_id":"`+callID+`","output":"ok"}`)
}

func usageRecord(offsetMs int64, responseID string, input, output int) string {
	return rolloutLine(offsetMs, "token_usage_record", fmt.Sprintf(
		`{"turn_id":"t1","response_id":"%s","usage":{"input_tokens":%d,"cached_input_tokens":0,"output_tokens":%d,"reasoning_output_tokens":0,"total_tokens":%d}}`,
		responseID, input, output, input+output))
}

func tokenCount(offsetMs int64, total, input, output int) string {
	return rolloutLine(offsetMs, "event_msg", fmt.Sprintf(
		`{"type":"token_count","info":{"total_token_usage":{"input_tokens":0,"output_tokens":0,"total_tokens":%d},"last_token_usage":{"input_tokens":%d,"cached_input_tokens":%d,"output_tokens":%d,"reasoning_output_tokens":7,"total_tokens":%d},"model_context_window":258400},"rate_limits":{}}`,
		total, input, input/2, output, input+output))
}

func taskComplete(offsetMs int64, turnID string, ttftMs int64) string {
	return rolloutLine(offsetMs, "event_msg", fmt.Sprintf(
		`{"type":"task_complete","turn_id":"%s","started_at":1788526549,"completed_at":1788526688,"duration_ms":138933,"time_to_first_token_ms":%d}`,
		turnID, ttftMs))
}

func assertTimings(t *testing.T, got, want []core.ResponseTiming) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d timings %+v, want %d %+v", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("timing %d:\n got  %+v\n want %+v", i, got[i], want[i])
		}
	}
}

func TestResponseTimingsFromLines_UsageRecordFormat(t *testing.T) {
	lines := []string{
		taskStarted(0, "t1"),
		messageItem(1_000, "developer"),
		turnContext(1_100, "t1", "gpt-5.6-sol"),
		messageItem(1_200, "user"),
		reasoningItem(3_000),
		messageItem(4_000, "assistant"),
		toolCall(7_000, "custom_tool_call", "call_a"),
		usageRecord(7_100, "resp_1", 26_160, 246),
		toolOutput(7_900, "custom_tool_call_output", "call_a"),
		tokenCount(7_950, 26_406, 26_160, 246),
		// Rate-limit refresh: same cumulative total, not a response.
		tokenCount(8_000, 26_406, 26_160, 246),
		reasoningItem(10_000),
		messageItem(12_000, "assistant"),
		usageRecord(12_100, "resp_2", 32_142, 310),
		tokenCount(12_150, 58_858, 32_142, 310),
		taskComplete(12_200, "t1", 2_884),
	}
	assertTimings(t, ResponseTimingsFromLines(lines), []core.ResponseTiming{
		{ID: "resp_1", Model: "gpt-5.6-sol", StartedMs: atMs(1_200), FirstTokenMs: atMs(2_884), CompletedMs: atMs(7_100), InputTokens: 26_160, OutputTokens: 246},
		{ID: "resp_2", Model: "gpt-5.6-sol", StartedMs: atMs(7_900), CompletedMs: atMs(12_100), InputTokens: 32_142, OutputTokens: 310},
	})
}

// Older rollouts have no token_usage_record and write token_count only after
// the response's tools finished.
func TestResponseTimingsFromLines_TokenCountOnlyFormat(t *testing.T) {
	lines := []string{
		taskStarted(0, "t1"),
		turnContext(10, "t1", "gpt-5.5"),
		messageItem(30, "user"),
		reasoningItem(2_400),
		toolCall(6_200, "function_call", "call_a"),
		toolCall(6_250, "function_call", "call_b"),
		toolOutput(8_900, "function_call_output", "call_a"),
		toolOutput(9_000, "function_call_output", "call_b"),
		tokenCount(9_000, 1_000, 900, 100),
		reasoningItem(10_600),
		messageItem(12_000, "assistant"),
		tokenCount(12_020, 2_500, 1_300, 200),
		// Without time_to_first_token_ms no first-token time is recorded.
		taskComplete(12_040, "t1", 0),
	}
	assertTimings(t, ResponseTimingsFromLines(lines), []core.ResponseTiming{
		{ID: "tc:" + at(9_000), Model: "gpt-5.5", StartedMs: atMs(30), CompletedMs: atMs(6_250), InputTokens: 900, OutputTokens: 100},
		{ID: "tc:" + at(12_020), Model: "gpt-5.5", StartedMs: atMs(9_000), CompletedMs: atMs(12_020), InputTokens: 1_300, OutputTokens: 200},
	})
}

// Auto-compaction is a model request with a usage record but no items; it
// starts at the trigger the next regular response would otherwise claim, and
// the turn's next request starts once the compacted history is written.
func TestResponseTimingsFromLines_CompactionRequest(t *testing.T) {
	lines := []string{
		taskStarted(0, "t1"),
		turnContext(10, "t1", "gpt-5.6-luna"),
		messageItem(100, "user"),
		reasoningItem(2_000),
		toolCall(2_500, "custom_tool_call", "call_a"),
		usageRecord(2_600, "resp_1", 10, 5),
		toolOutput(30_000, "custom_tool_call_output", "call_a"),
		tokenCount(30_010, 15, 10, 5),
		usageRecord(130_000, "resp_compact", 23_776, 900),
		rolloutLine(130_010, "compacted", `{"message":"","replacement_history":[]}`),
		turnContext(130_010, "t1", "gpt-5.6-luna"),
		tokenCount(130_020, 15, 0, 0),
		reasoningItem(132_000),
		messageItem(133_000, "assistant"),
		usageRecord(133_100, "resp_2", 4_000, 50),
		tokenCount(133_150, 4_065, 4_000, 50),
		taskComplete(133_200, "t1", 1_500),
	}
	assertTimings(t, ResponseTimingsFromLines(lines), []core.ResponseTiming{
		{ID: "resp_1", Model: "gpt-5.6-luna", StartedMs: atMs(100), FirstTokenMs: atMs(1_500), CompletedMs: atMs(2_600), InputTokens: 10, OutputTokens: 5},
		{ID: "resp_compact", Model: "gpt-5.6-luna", StartedMs: atMs(30_000), CompletedMs: atMs(130_000), InputTokens: 23_776, OutputTokens: 900},
		{ID: "resp_2", Model: "gpt-5.6-luna", StartedMs: atMs(130_010), CompletedMs: atMs(133_100), InputTokens: 4_000, OutputTokens: 50},
	})
}

func TestResponseTimingsFromLines_FirstTokenOutsideSpanIsDropped(t *testing.T) {
	lines := []string{
		taskStarted(0, "t1"),
		messageItem(100, "user"),
		messageItem(2_000, "assistant"),
		usageRecord(2_100, "resp_1", 10, 5),
		tokenCount(2_150, 15, 10, 5),
		taskComplete(2_200, "t1", 9_000),
	}
	got := ResponseTimingsFromLines(lines)
	if len(got) != 1 || got[0].FirstTokenMs != 0 {
		t.Fatalf("got %+v", got)
	}
}

func TestResponseTimingsFromLines_InFlight(t *testing.T) {
	turn := []string{
		taskStarted(0, "t1"),
		turnContext(10, "t1", "gpt-5.6-sol"),
		messageItem(100, "user"),
	}
	firstResponse := append(append([]string{}, turn...),
		reasoningItem(2_000),
		toolCall(3_000, "custom_tool_call", "call_a"),
		toolCall(3_050, "custom_tool_call", "call_b"),
		usageRecord(3_100, "resp_1", 10, 5),
		toolOutput(4_000, "custom_tool_call_output", "call_a"),
	)
	pendingAfter := func(offsetMs int64) core.ResponseTiming {
		return core.ResponseTiming{ID: "pending:" + at(offsetMs), Model: "gpt-5.6-sol", StartedMs: atMs(offsetMs)}
	}

	t.Run("request sent, nothing streamed yet", func(t *testing.T) {
		got := ResponseTimingsFromLines(turn)
		assertTimings(t, got, []core.ResponseTiming{pendingAfter(100)})
	})
	t.Run("response streaming items", func(t *testing.T) {
		got := ResponseTimingsFromLines(append(append([]string{}, turn...), reasoningItem(2_000)))
		assertTimings(t, got, []core.ResponseTiming{pendingAfter(100)})
	})
	t.Run("parallel tool call still running", func(t *testing.T) {
		got := ResponseTimingsFromLines(firstResponse)
		if len(got) != 1 || got[0].ID != "resp_1" {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("all tool outputs written", func(t *testing.T) {
		lines := append(append([]string{}, firstResponse...),
			toolOutput(4_500, "custom_tool_call_output", "call_b"),
			tokenCount(4_510, 15, 10, 5),
		)
		got := ResponseTimingsFromLines(lines)
		if len(got) != 2 || got[0].ID != "resp_1" {
			t.Fatalf("got %+v", got)
		}
		assertTimings(t, got[1:], []core.ResponseTiming{pendingAfter(4_500)})
	})
	t.Run("turn ended", func(t *testing.T) {
		lines := append(append([]string{}, turn...), rolloutLine(500, "event_msg", `{"type":"turn_aborted","turn_id":"t1"}`))
		if got := ResponseTimingsFromLines(lines); len(got) != 0 {
			t.Fatalf("got %+v", got)
		}
	})
}

func TestResponseTimingsFromLines_IgnoresNonResponses(t *testing.T) {
	lines := []string{
		// A cut tail starting at a token_count has no items to pair it with.
		tokenCount(0, 100, 90, 10),
		rolloutLine(10, "event_msg", `{"type":"token_count","info":null,"rate_limits":{}}`),
		"not json",
		messageItem(100, "user"),
		messageItem(2_000, "assistant"),
		usageRecord(2_100, "resp_1", 10, 5),
		// A repeated record for the same response is counted once.
		usageRecord(2_120, "resp_1", 10, 5),
		tokenCount(2_150, 115, 10, 5),
		rolloutLine(2_200, "event_msg", `{"type":"task_complete","turn_id":"t1"}`),
	}
	got := ResponseTimingsFromLines(lines)
	assertTimings(t, got, []core.ResponseTiming{
		{ID: "resp_1", StartedMs: atMs(100), CompletedMs: atMs(2_100), InputTokens: 10, OutputTokens: 5},
	})
}

func TestLeadingTimestampMs(t *testing.T) {
	if ms, ok := leadingTimestampMs(`{"timestamp": "` + at(1_500) + `", "type": "x"}`); !ok || ms != atMs(1_500) {
		t.Fatalf("got %d %v", ms, ok)
	}
	if _, ok := leadingTimestampMs(`{"type":"x","timestamp":"` + at(0) + `"}`); ok {
		t.Fatal("timestamp not leading must not parse")
	}
}

func TestResolveResponseTimingsIn_WindowAndInFlight(t *testing.T) {
	home := t.TempDir()
	sessionID := "01a06c7d-598b-75a2-90cc-4f8dbf60e164"
	dir := filepath.Join(home, "sessions", "2026", "09", "04")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	hour := int64(time.Hour / time.Millisecond)
	lines := []string{
		// The rollout's provider comes from session_meta, not Codex's default.
		rolloutLine(-2*hour, "session_meta", `{"session_id":"`+sessionID+`","cwd":"/repo","model_provider":"ollama-launch"}`),
		taskStarted(-2*hour, "t0"),
		messageItem(-2*hour+100, "user"),
		messageItem(-2*hour+2_000, "assistant"),
		usageRecord(-2*hour+2_100, "resp_old", 10, 5),
		tokenCount(-2*hour+2_150, 15, 10, 5),
		taskComplete(-2*hour+2_200, "t0", 0),
		taskStarted(0, "t1"),
		turnContext(10, "t1", "gpt-5.6-sol"),
		messageItem(100, "user"),
		messageItem(2_000, "assistant"),
		toolCall(2_050, "custom_tool_call", "call_a"),
		usageRecord(2_100, "resp_new", 20, 8),
		toolOutput(3_000, "custom_tool_call_output", "call_a"),
		tokenCount(3_010, 43, 20, 8),
	}
	path := filepath.Join(dir, "rollout-2026-09-04T12-55-49-"+sessionID+".jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	got := ResolveResponseTimingsIn(home, &sessionID, nil, atMs(-hour))
	assertTimings(t, got, []core.ResponseTiming{
		{ID: "resp_new", Provider: "ollama-launch", Model: "gpt-5.6-sol", StartedMs: atMs(100), CompletedMs: atMs(2_100), InputTokens: 20, OutputTokens: 8},
		{ID: "pending:" + at(3_000), Provider: "ollama-launch", Model: "gpt-5.6-sol", StartedMs: atMs(3_000)},
	})

	unknown := "00000000-0000-0000-0000-000000000000"
	if got := ResolveResponseTimingsIn(home, &unknown, nil, 0); got != nil {
		t.Fatalf("unknown session: got %+v", got)
	}
}
