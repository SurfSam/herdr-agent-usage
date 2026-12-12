package omp

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/senna-lang/herdr-agent-usage/internal/core"
	"github.com/senna-lang/herdr-agent-usage/internal/provider"
)

// Fixture lines mirror OMP's real message entries (field names copied from
// ~/.omp/agent/sessions); content is synthetic.
const (
	tUser = `{"type":"message","id":"u1","parentId":null,"timestamp":"2026-12-11T14:40:00.000Z","message":{"role":"user","content":[{"type":"text","text":"hi"}],"timestamp":1797000000000}}`
	// Tool-use response with two parallel tool calls and full OMP stamps.
	tAssistantTools = `{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-12-11T14:40:03.000Z","message":{"role":"assistant","content":[{"type":"thinking","thinking":"x"},{"type":"toolCall","id":"tc1","name":"read","arguments":{}},{"type":"toolCall","id":"tc2","name":"read","arguments":{}}],"api":"anthropic-messages","provider":"anthropic","model":"claude-opus-5-5","usage":{"input":4,"output":281,"cacheRead":18716,"cacheWrite":20761,"totalTokens":39762,"cost":{"total":0.1},"reasoningTokens":23},"stopReason":"toolUse","timestamp":1797000000010,"requestId":"req_1","responseId":"msg_1","duration":2966.7,"ttft":942.8,"completedAt":1797000002977}}`
	tResult1        = `{"type":"message","id":"r1","parentId":"a1","timestamp":"2026-12-11T14:40:03.100Z","message":{"role":"toolResult","toolCallId":"tc1","content":[{"type":"text","text":"ok"}],"timestamp":1797000003100}}`
	tResult2        = `{"type":"message","id":"r2","parentId":"r1","timestamp":"2026-12-11T14:40:03.200Z","message":{"role":"toolResult","toolCallId":"tc2","content":[{"type":"text","text":"ok"}],"timestamp":1797000003200}}`
	tAssistantStop  = `{"type":"message","id":"a2","parentId":"r2","timestamp":"2026-12-11T14:40:06.000Z","message":{"role":"assistant","content":[{"type":"text","text":"done"}],"provider":"anthropic","model":"claude-opus-5-5","usage":{"input":10,"output":50,"cacheRead":100,"cacheWrite":0,"totalTokens":160},"stopReason":"stop","timestamp":1797000003210,"responseId":"msg_2","duration":2000,"ttft":500,"completedAt":1797000005210}}`
	// Side request bookkeeping; not a pane response.
	tModelUsage = `{"type":"model_usage","id":"m1","timestamp":"2026-12-11T14:40:06.500Z","model":"claude-haiku","usage":{"input":5,"output":5}}`

	// A task subagent's transcript head, on a gateway provider from models.yml.
	tSubSession     = `{"type":"session","version":3,"id":"sub","timestamp":"2026-12-11T14:40:49.000Z","cwd":"/repo","forkTrigger":"task"}`
	tSubModelChange = `{"type":"model_change","id":"mc","parentId":null,"timestamp":"2026-12-11T14:40:49.100Z","model":"sipgate/sipgate-coding-plus","resolvedModelIsFallback":false}`
	tSubPrompt      = `{"type":"message","id":"su","parentId":"mc","timestamp":"2026-12-11T14:40:50.000Z","message":{"role":"user","content":[{"type":"text","text":"scout"}],"timestamp":1797000050000}}`
	tSubReply       = `{"type":"message","id":"sa","parentId":"su","timestamp":"2026-12-11T14:40:51.000Z","message":{"role":"assistant","content":[{"type":"text","text":"found"}],"api":"anthropic-messages","provider":"sipgate","model":"sipgate-coding-plus","usage":{"input":5666,"output":149,"cacheRead":0,"cacheWrite":0},"stopReason":"stop","timestamp":1797000050100,"responseId":"msg_sub","duration":619,"ttft":323,"completedAt":1797000050719}}`
)

func TestResponseTimingsMapsCompletedResponses(t *testing.T) {
	got := ResponseTimingsFromLines([]string{tUser, tAssistantTools, tResult1, tResult2, tAssistantStop, tModelUsage})
	want := []core.ResponseTiming{
		{ID: "msg_1", Provider: "anthropic", Model: "claude-opus-5-5", StartedMs: 1797000000010, FirstTokenMs: 1797000000953, CompletedMs: 1797000002977, InputTokens: 4 + 18716 + 20761, OutputTokens: 281},
		{ID: "msg_2", Provider: "anthropic", Model: "claude-opus-5-5", StartedMs: 1797000003210, FirstTokenMs: 1797000003710, CompletedMs: 1797000005210, InputTokens: 110, OutputTokens: 50},
	}
	assertTimings(t, got, want)
}

func TestResponseTimingsInFlightAfterUserPrompt(t *testing.T) {
	next := `{"type":"message","id":"u2","parentId":"a2","timestamp":"2026-12-11T14:41:00.000Z","message":{"role":"user","content":[],"timestamp":1797000060000}}`
	got := ResponseTimingsFromLines([]string{tUser, tAssistantTools, tResult1, tResult2, tAssistantStop, next})
	if len(got) != 3 {
		t.Fatalf("got %d timings, want 3: %+v", len(got), got)
	}
	pending := got[2]
	want := core.ResponseTiming{ID: "pending:u2", Provider: "anthropic", Model: "claude-opus-5-5", StartedMs: 1797000060000}
	if pending != want || !pending.InFlight() {
		t.Fatalf("pending = %+v, want %+v", pending, want)
	}
}

// A subagent's first request is in flight before any reply names its
// provider; the model_change selection at the head of its transcript does.
func TestResponseTimingsInFlightTakesProviderFromModelChange(t *testing.T) {
	got := ResponseTimingsFromLines([]string{tSubSession, tSubModelChange, tSubPrompt})
	want := []core.ResponseTiming{{ID: "pending:su", Provider: "sipgate", Model: "sipgate-coding-plus", StartedMs: 1797000050000}}
	assertTimings(t, got, want)
}

func TestResponseTimingsInFlightOnlyAfterLastToolResult(t *testing.T) {
	// One of two tool calls answered: the follow-up request is not sent yet.
	got := ResponseTimingsFromLines([]string{tUser, tAssistantTools, tResult1})
	if len(got) != 1 || got[0].InFlight() {
		t.Fatalf("partial tool results: got %+v, want only the completed response", got)
	}

	got = ResponseTimingsFromLines([]string{tUser, tAssistantTools, tResult1, tResult2})
	if len(got) != 2 {
		t.Fatalf("got %+v, want completed + pending", got)
	}
	want := core.ResponseTiming{ID: "pending:r2", Provider: "anthropic", Model: "claude-opus-5-5", StartedMs: 1797000003200}
	if got[1] != want {
		t.Fatalf("pending = %+v, want %+v", got[1], want)
	}
}

func TestResponseTimingsNothingInFlightAfterFinalOrAbortedAssistant(t *testing.T) {
	if got := ResponseTimingsFromLines([]string{tUser, tAssistantTools, tResult1, tResult2, tAssistantStop}); len(got) != 2 || got[1].InFlight() {
		t.Fatalf("final stop: got %+v", got)
	}
	// OMP writes a zero-output placeholder (timestamp == failure time) when a
	// request is aborted before streaming; it ends the request but is no response.
	aborted := `{"type":"message","id":"ab","parentId":"u1","timestamp":"2026-12-11T14:40:05.000Z","message":{"role":"assistant","content":[],"provider":"anthropic","model":"claude-opus-5-5","usage":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0},"stopReason":"aborted","timestamp":1797000005000,"completedAt":1797000005001}}`
	if got := ResponseTimingsFromLines([]string{tUser, aborted}); len(got) != 0 {
		t.Fatalf("aborted placeholder: got %+v, want none", got)
	}
	// An abort after streaming still served output: keep it, without a TTFT.
	partial := `{"type":"message","id":"ab2","parentId":"u1","timestamp":"2026-12-11T14:40:05.000Z","message":{"role":"assistant","content":[],"model":"claude-opus-5-5","usage":{"input":1,"output":8},"stopReason":"aborted","timestamp":1797000000100,"responseId":"msg_ab","completedAt":1797000005000}}`
	got := ResponseTimingsFromLines([]string{tUser, partial})
	want := []core.ResponseTiming{{ID: "msg_ab", Model: "claude-opus-5-5", StartedMs: 1797000000100, CompletedMs: 1797000005000, InputTokens: 1, OutputTokens: 8}}
	assertTimings(t, got, want)
}

func TestResponseTimingsPiFallbacks(t *testing.T) {
	// Stock Pi: no ttft/completedAt/responseId. Duration gives completion.
	withDuration := `{"type":"message","id":"p1","parentId":"u1","timestamp":"2026-12-11T14:40:09.000Z","message":{"role":"assistant","content":[],"model":"gpt-x","usage":{"input":7,"output":3,"cacheRead":0,"cacheWrite":0},"stopReason":"stop","timestamp":1797000000000,"duration":1500.4}}`
	// No duration either: the line's ISO write time is the completion stamp.
	bare := `{"type":"message","id":"p2","parentId":"p1","timestamp":"2026-12-11T14:40:09.500Z","message":{"role":"assistant","content":[],"model":"gpt-x","usage":{"input":1,"output":2},"stopReason":"stop","timestamp":1797000008000,"ttft":0}}`
	got := ResponseTimingsFromLines([]string{withDuration, bare})
	want := []core.ResponseTiming{
		{ID: "p1", Model: "gpt-x", StartedMs: 1797000000000, CompletedMs: 1797000001500, InputTokens: 7, OutputTokens: 3},
		{ID: "p2", Model: "gpt-x", StartedMs: 1797000008000, CompletedMs: parseISOMs("2026-12-11T14:40:09.500Z"), InputTokens: 1, OutputTokens: 2},
	}
	assertTimings(t, got, want)
}

func TestResponseTimingsDedupesResponseID(t *testing.T) {
	dup := strings.Replace(tAssistantStop, `"id":"a2"`, `"id":"a2-copy"`, 1)
	got := ResponseTimingsFromLines([]string{tAssistantStop, dup, "not json", ""})
	if len(got) != 1 || got[0].ID != "msg_2" {
		t.Fatalf("got %+v, want one msg_2", got)
	}
}

func TestOMPProviderResolvesTimingsFromTranscriptTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	// msg_1 completes at ...2977, msg_2 at ...5210; the prompt after them is in flight.
	next := `{"type":"message","id":"u2","parentId":"a2","timestamp":"2026-12-11T14:41:00.000Z","message":{"role":"user","content":[],"timestamp":1797000060000}}`
	content := strings.Join([]string{tUser, tAssistantTools, tResult1, tResult2, tAssistantStop, next}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	input := provider.UsageResolveInput{Session: &provider.AgentSession{Kind: "path", Value: path}}

	got := Provider.ResolveResponseTimings(input, 1797000004000)
	if len(got) != 2 || got[0].ID != "msg_2" || got[1].ID != "pending:u2" {
		t.Fatalf("got %+v, want msg_2 then pending:u2", got)
	}
	// An in-flight request started before sinceMs is still reported (within the
	// tail lookback), while every response completed before it is dropped.
	if got := PiProvider.ResolveResponseTimings(input, 1797000070000); len(got) != 1 || got[0].ID != "pending:u2" {
		t.Fatalf("late window: got %+v, want only pending:u2", got)
	}

	missing := provider.UsageResolveInput{Session: &provider.AgentSession{Kind: "path", Value: path + ".gone"}}
	if got := Provider.ResolveResponseTimings(missing, 0); got != nil {
		t.Fatalf("missing transcript: got %+v, want nil", got)
	}
}

func TestOMPProviderAddsSubagentTranscripts(t *testing.T) {
	root := t.TempDir()
	write := func(rel string, lines ...string) string {
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	const sinceMs = 1797000004000
	session := write("s.jsonl", tUser, tAssistantTools, tResult1, tResult2, tAssistantStop)
	// A subagent beside the session, and one it spawned in turn.
	write(filepath.Join("s", "Scout.jsonl"), tSubSession, tSubModelChange, tSubPrompt, tSubReply)
	write(filepath.Join("s", "Scout", "Nested.jsonl"), tSubSession, tSubModelChange, tSubPrompt)
	// Last written before the lookback: never opened, though its reply's
	// stamps would fall inside the window.
	stale := write(filepath.Join("s", "Old.jsonl"), tSubSession, tSubModelChange, tSubPrompt, strings.Replace(tSubReply, "msg_sub", "msg_old", 1))
	old := time.UnixMilli(sinceMs - timingLookbackMs - 60_000)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}

	got := Provider.ResolveResponseTimings(provider.UsageResolveInput{Session: &provider.AgentSession{Kind: "path", Value: session}}, sinceMs)
	ids := map[string]string{}
	for _, r := range got {
		ids[r.ID] = r.Provider
	}
	want := map[string]string{"msg_2": "anthropic", "msg_sub": "sipgate", "pending:su": "sipgate"}
	if len(ids) != len(want) || len(got) != 3 {
		t.Fatalf("got %+v, want ids %v", got, want)
	}
	for id, p := range want {
		if ids[id] != p {
			t.Fatalf("got %+v, want ids %v", got, want)
		}
	}
}

func assertTimings(t *testing.T, got, want []core.ResponseTiming) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d timings %+v, want %d %+v", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("timing %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}
