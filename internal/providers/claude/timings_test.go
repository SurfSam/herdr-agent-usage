/**
 * Tests for ResponseTimingsFromLines and the Claude timing resolver.
 */
package claude

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/senna-lang/herdr-agent-usage/internal/core"
	"github.com/senna-lang/herdr-agent-usage/internal/provider"
)

const timingBase = "2026-11-27T10:00:00.000Z"

// at returns the fixture timestamp offset ms after timingBase.
func at(ms int64) string {
	base, _ := time.Parse(time.RFC3339Nano, timingBase)
	return base.Add(time.Duration(ms) * time.Millisecond).UTC().Format("2006-01-02T15:04:05.000Z")
}

func atMs(ms int64) int64 {
	base, _ := time.Parse(time.RFC3339Nano, timingBase)
	return base.UnixMilli() + ms
}

func jsonLine(t *testing.T, v map[string]any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func apiRequestLine(t *testing.T, id, querySource string, ms int64) string {
	return jsonLine(t, map[string]any{
		"type": "api-request", "id": id, "timestamp": at(ms),
		"querySource": querySource, "version": "2.1.314",
		"params": map[string]any{"model": "claude-opus-5-5"},
	})
}

func userLine(t *testing.T, uuid, parent string, ms int64, content any) string {
	return jsonLine(t, map[string]any{
		"type": "user", "uuid": uuid, "parentUuid": parent, "isSidechain": false,
		"timestamp": at(ms), "message": map[string]any{"role": "user", "content": content},
	})
}

// blockFixture is one assistant transcript entry (one content block).
type blockFixture struct {
	uuid, parent, msgID, requestRef, blockType string
	ms                                         int64
	thinkingMs                                 any
	output                                     int
	sidechain                                  bool
}

func blockLine(t *testing.T, b blockFixture) string {
	entry := map[string]any{
		"type": "assistant", "uuid": b.uuid, "parentUuid": b.parent,
		"isSidechain": b.sidechain, "timestamp": at(b.ms), "requestId": "req_" + b.msgID,
		"thinkingDurationMs": b.thinkingMs,
		"message": map[string]any{
			"id": b.msgID, "model": "claude-opus-5-5", "stop_reason": "tool_use",
			"content": []any{map[string]any{"type": b.blockType}},
			"usage": map[string]any{
				"input_tokens": 2, "cache_creation_input_tokens": 300,
				"cache_read_input_tokens": 1000, "output_tokens": b.output,
			},
		},
	}
	if b.requestRef != "" {
		entry["requestRef"] = b.requestRef
	}
	return jsonLine(t, entry)
}

func TestResponseTimingsFromLines_RequestMarkerAndThinking(t *testing.T) {
	lines := []string{
		userLine(t, "u1", "", 0, "do it"),
		apiRequestLine(t, "r1", "repl_main_thread", 100),
		blockLine(t, blockFixture{uuid: "a1", parent: "u1", msgID: "msg_1", requestRef: "r1", blockType: "thinking", ms: 2100, thinkingMs: 600, output: 250}),
		blockLine(t, blockFixture{uuid: "a2", parent: "a1", msgID: "msg_1", requestRef: "r1", blockType: "text", ms: 2500, output: 250}),
		blockLine(t, blockFixture{uuid: "a3", parent: "a2", msgID: "msg_1", requestRef: "r1", blockType: "tool_use", ms: 4100, output: 270}),
	}
	got := ResponseTimingsFromLines(lines)
	want := []core.ResponseTiming{{
		ID: "msg_1", Model: "claude-opus-5-5",
		StartedMs: atMs(100), FirstTokenMs: atMs(1500), CompletedMs: atMs(4100),
		InputTokens: 1302, OutputTokens: 270,
	}}
	assertTimings(t, got, want)
}

func TestResponseTimingsFromLines_FallsBackToTriggerEntryWithoutMarkers(t *testing.T) {
	lines := []string{
		userLine(t, "u1", "", 0, "do it"),
		// Older transcripts: no api-request, no requestRef. The first block
		// is text, so no first token can be derived.
		blockLine(t, blockFixture{uuid: "a1", parent: "u1", msgID: "msg_1", blockType: "text", ms: 3000, output: 40}),
		blockLine(t, blockFixture{uuid: "a2", parent: "a1", msgID: "msg_1", blockType: "tool_use", ms: 3500, output: 40}),
		userLine(t, "u2", "a2", 4000, []any{map[string]any{"type": "tool_result", "content": "ok"}}),
		blockLine(t, blockFixture{uuid: "a3", parent: "u2", msgID: "msg_2", blockType: "thinking", ms: 6000, thinkingMs: nil, output: 10}),
	}
	got := ResponseTimingsFromLines(lines)
	want := []core.ResponseTiming{
		{ID: "msg_1", Model: "claude-opus-5-5", StartedMs: atMs(0), CompletedMs: atMs(3500), InputTokens: 1302, OutputTokens: 40},
		{ID: "msg_2", Model: "claude-opus-5-5", StartedMs: atMs(4000), CompletedMs: atMs(6000), InputTokens: 1302, OutputTokens: 10},
	}
	assertTimings(t, got, want)
}

func TestResponseTimingsFromLines_EarliestBlockWinsWhenWrittenOutOfOrder(t *testing.T) {
	lines := []string{
		userLine(t, "u1", "", 0, "go"),
		apiRequestLine(t, "r1", "repl_main_thread", 10),
		// The text block lands first in the file but finished later; the
		// thinking block's parent chain still resolves to u1.
		blockLine(t, blockFixture{uuid: "a2", parent: "a1", msgID: "msg_1", requestRef: "r1", blockType: "text", ms: 900, output: 30}),
		blockLine(t, blockFixture{uuid: "a1", parent: "u1", msgID: "msg_1", requestRef: "r1", blockType: "thinking", ms: 700, thinkingMs: 200, output: 30}),
		// Duplicate of a block (e.g. rewritten on resume) must not create a
		// second response.
		blockLine(t, blockFixture{uuid: "a2", parent: "a1", msgID: "msg_1", requestRef: "r1", blockType: "text", ms: 900, output: 30}),
	}
	got := ResponseTimingsFromLines(lines)
	want := []core.ResponseTiming{{
		ID: "msg_1", Model: "claude-opus-5-5",
		StartedMs: atMs(10), FirstTokenMs: atMs(500), CompletedMs: atMs(900),
		InputTokens: 1302, OutputTokens: 30,
	}}
	assertTimings(t, got, want)
}

func TestResponseTimingsFromLines_InFlight(t *testing.T) {
	lines := []string{
		userLine(t, "u1", "", 0, "go"),
		apiRequestLine(t, "r1", "repl_main_thread", 100),
		blockLine(t, blockFixture{uuid: "a1", parent: "u1", msgID: "msg_1", requestRef: "r1", blockType: "tool_use", ms: 900, output: 30}),
		userLine(t, "u2", "a1", 1000, []any{map[string]any{"type": "tool_result", "content": "ok"}}),
		apiRequestLine(t, "r2", "repl_main_thread", 1100),
	}
	got := ResponseTimingsFromLines(lines)
	want := []core.ResponseTiming{
		{ID: "msg_1", Model: "claude-opus-5-5", StartedMs: atMs(100), CompletedMs: atMs(900), InputTokens: 1302, OutputTokens: 30},
		{ID: "pending:r2", Model: "claude-opus-5-5", StartedMs: atMs(1100)},
	}
	assertTimings(t, got, want)
}

func TestResponseTimingsFromLines_SettledRequestsAreNotInFlight(t *testing.T) {
	cases := map[string][]string{
		"retried": {
			apiRequestLine(t, "r1", "repl_main_thread", 0),
			apiRequestLine(t, "r2", "repl_main_thread", 300),
			blockLine(t, blockFixture{uuid: "a1", parent: "u0", msgID: "msg_1", requestRef: "r2", blockType: "text", ms: 900, output: 5}),
		},
		"interrupted": {
			apiRequestLine(t, "r1", "repl_main_thread", 0),
			userLine(t, "u1", "", 500, []any{map[string]any{"type": "text", "text": "[Request interrupted by user]"}}),
		},
		"api error": {
			apiRequestLine(t, "r1", "repl_main_thread", 0),
			jsonLine(t, map[string]any{
				"type": "assistant", "uuid": "e1", "timestamp": at(200), "isApiErrorMessage": true,
				"message": map[string]any{"id": "e1", "model": "<synthetic>", "content": []any{map[string]any{"type": "text", "text": "API Error"}}},
			}),
		},
		"turn ended": {
			apiRequestLine(t, "r1", "repl_main_thread", 0),
			jsonLine(t, map[string]any{"type": "system", "subtype": "turn_duration", "timestamp": at(400)}),
		},
	}
	for name, lines := range cases {
		t.Run(name, func(t *testing.T) {
			for _, r := range ResponseTimingsFromLines(lines) {
				if r.CompletedMs == 0 {
					t.Fatalf("unexpected in-flight entry %+v", r)
				}
			}
		})
	}
}

func TestResponseTimingsFromLines_QuotedInterruptDoesNotSettle(t *testing.T) {
	lines := []string{
		apiRequestLine(t, "r1", "repl_main_thread", 0),
		// A tool result that merely contains the marker text is not a cancel.
		userLine(t, "u1", "", 500, []any{map[string]any{"type": "tool_result", "content": "grep: [Request interrupted by user]"}}),
	}
	got := ResponseTimingsFromLines(lines)
	if len(got) != 1 || got[0].ID != "pending:r1" {
		t.Fatalf("got %+v, want pending:r1", got)
	}
}

func TestResponseTimingsFromLines_SkipsSyntheticAndKeepsSidechains(t *testing.T) {
	lines := []string{
		userLine(t, "u1", "", 0, "go"),
		jsonLine(t, map[string]any{
			"type": "assistant", "uuid": "s1", "parentUuid": "u1", "timestamp": at(100),
			"message": map[string]any{"id": "syn", "model": "<synthetic>", "usage": map[string]any{"output_tokens": 0}},
		}),
		blockLine(t, blockFixture{uuid: "a1", parent: "u1", msgID: "msg_side", blockType: "text", ms: 800, output: 12, sidechain: true}),
		"not json",
	}
	got := ResponseTimingsFromLines(lines)
	want := []core.ResponseTiming{
		{ID: "msg_side", Model: "claude-opus-5-5", StartedMs: atMs(0), CompletedMs: atMs(800), InputTokens: 1302, OutputTokens: 12},
	}
	assertTimings(t, got, want)
}

func TestResponseTimingsFromLines_NoResponses(t *testing.T) {
	if got := ResponseTimingsFromLines([]string{userLine(t, "u1", "", 0, "hi")}); got != nil {
		t.Fatalf("got %+v, want nil", got)
	}
}

func TestProvider_ResolveResponseTimings(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CLAUDE_PROJECTS_ROOT", root)
	path := writeSessionFile(t, root, "-home-user-proj", providerTestSessionID)
	lines := []string{
		// Older than sinceMs minus the lookback: the scan stops here.
		userLine(t, "u0", "", -3_600_000, "old"),
		blockLine(t, blockFixture{uuid: "a0", parent: "u0", msgID: "msg_old", blockType: "text", ms: -3_599_000, output: 5}),
		// Before sinceMs but inside the lookback: read, yet completed before
		// the window, so omitted.
		userLine(t, "u1", "a0", -120_000, "earlier"),
		blockLine(t, blockFixture{uuid: "a1", parent: "u1", msgID: "msg_early", blockType: "text", ms: -100_000, output: 5}),
		apiRequestLine(t, "r2", "repl_main_thread", -1000),
		blockLine(t, blockFixture{uuid: "a2", parent: "a1", msgID: "msg_new", requestRef: "r2", blockType: "text", ms: 2000, output: 50}),
		apiRequestLine(t, "r3", "repl_main_thread", 3000),
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := Provider.ResolveResponseTimings(provider.UsageResolveInput{
		Session: &provider.AgentSession{Kind: "id", Value: providerTestSessionID},
	}, atMs(0))
	want := []core.ResponseTiming{
		{ID: "msg_new", Provider: "anthropic", Model: "claude-opus-5-5", StartedMs: atMs(-1000), CompletedMs: atMs(2000), InputTokens: 1302, OutputTokens: 50},
		{ID: "pending:r3", Provider: "anthropic", Model: "claude-opus-5-5", StartedMs: atMs(3000)},
	}
	assertTimings(t, got, want)

	if got := Provider.ResolveResponseTimings(provider.UsageResolveInput{
		Session: &provider.AgentSession{Kind: "path", Value: path},
	}, 0); got != nil {
		t.Fatalf("non-id session: got %+v, want nil", got)
	}
}

func assertTimings(t *testing.T, got, want []core.ResponseTiming) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d timings %+v, want %d %+v", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("timing %d:\n got %+v\nwant %+v", i, got[i], want[i])
		}
	}
}
