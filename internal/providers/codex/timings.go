/**
 * Per-response timing facts from a Codex rollout jsonl.
 *
 * Codex writes each response item (reasoning, assistant message, tool call) as
 * it finishes streaming, then closes the response with a token_usage_record
 * (newer versions, carries the response id) and an event_msg/token_count. The
 * request start is never stamped, so it is taken from the newest request
 * trigger (turn start, user/agent input, tool output) written before the
 * response's first item. A context compaction request is recorded like a
 * response but without items. First-token time is recorded only per turn, on
 * task_complete, so only the turn's first streamed response can carry it.
 */
package codex

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/senna-lang/herdr-agent-usage/internal/core"
	"github.com/senna-lang/herdr-agent-usage/internal/fsutil"
	"github.com/senna-lang/herdr-agent-usage/internal/provider"
)

const (
	// timingTailMaxBytes caps how much of a rollout one timing read scans.
	timingTailMaxBytes = 32 << 20
	// timingLookbackMs keeps a request trigger written shortly before a
	// response inside the window, so start pairing and in-flight detection hold.
	timingLookbackMs = int64(10 * time.Minute / time.Millisecond)
	// pendingIDPrefix marks a synthesized in-flight entry.
	pendingIDPrefix = "pending:"
	// tokenCountIDPrefix ids a response whose rollout has no response id.
	tokenCountIDPrefix = "tc:"
)

// timingLine is the subset of a rollout line the timing parser reads. Every
// payload kind decodes into the same shape; absent fields stay zero.
type timingLine struct {
	Timestamp string         `json:"timestamp"`
	Type      string         `json:"type"`
	Payload   *timingPayload `json:"payload"`
}

type timingPayload struct {
	Type   string `json:"type"`
	Role   string `json:"role"`
	CallID string `json:"call_id"`
	TurnID string `json:"turn_id"`
	// Model is set on turn_context lines.
	Model string `json:"model"`
	// ResponseID and Usage are set on token_usage_record lines.
	ResponseID string            `json:"response_id"`
	Usage      *timingTokenUsage `json:"usage"`
	// Info is set (or null) on event_msg/token_count lines.
	Info *struct {
		TotalTokenUsage *timingTokenUsage `json:"total_token_usage"`
		LastTokenUsage  *timingTokenUsage `json:"last_token_usage"`
	} `json:"info"`
	// TimeToFirstTokenMs is set on newer event_msg/task_complete lines and is
	// measured from the turn's task_started.
	TimeToFirstTokenMs int64 `json:"time_to_first_token_ms"`
}

// timingTokenUsage is Codex's token block. input_tokens already includes
// cached_input_tokens and output_tokens already includes reasoning tokens.
type timingTokenUsage struct {
	InputTokens  float64  `json:"input_tokens"`
	OutputTokens float64  `json:"output_tokens"`
	TotalTokens  *float64 `json:"total_tokens"`
}

// requestTrigger is a line after which Codex sends a model request.
type requestTrigger struct {
	ms int64
	ts string
}

// responseDraft is a response whose items are streaming in but whose
// completion has not been recorded yet.
type responseDraft struct {
	start      requestTrigger
	lastItemMs int64
	// toolOutputSince reports a tool output written after this response's
	// items: older Codex defers token_count until its tools finish, so the
	// token_count stamp no longer marks the response's end.
	toolOutputSince bool
}

// turnState tracks the turn whose task_complete may carry a first-token time.
type turnState struct {
	id      string
	startMs int64
	// firstIdx indexes the turn's first emitted response, -1 before it.
	firstIdx int
}

type timingParser struct {
	out   []core.ResponseTiming
	seen  map[string]bool
	model string
	// trigger is the newest request trigger no response has claimed yet.
	trigger *requestTrigger
	draft   *responseDraft
	// openCalls holds call ids of the latest response's tool calls that have
	// no output yet; while any is open a tool, not the model, is running.
	openCalls map[string]bool
	lastTotal *float64
	// awaitingCount is set after a token_usage_record already emitted the
	// response, so the token_count that follows confirms it instead.
	awaitingCount bool
	turn          turnState
}

// ResponseTimingsFromLines derives per-response timings from rollout lines in
// file order: one entry per completed model response, plus one in-flight entry
// when a request was triggered and neither a response nor the turn's end
// followed.
func ResponseTimingsFromLines(lines []string) []core.ResponseTiming {
	p := timingParser{
		seen:      map[string]bool{},
		openCalls: map[string]bool{},
		turn:      turnState{firstIdx: -1},
	}
	for _, raw := range lines {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		var line timingLine
		if err := json.Unmarshal([]byte(raw), &line); err != nil || line.Payload == nil {
			continue
		}
		p.consume(line)
	}
	p.appendInFlight()
	return p.out
}

func (p *timingParser) consume(line timingLine) {
	ms, _ := parseTimestampMs(line.Timestamp)
	payload := line.Payload
	switch line.Type {
	case "turn_context":
		if payload.Model != "" {
			p.model = payload.Model
		}
	case "token_usage_record":
		p.onUsageRecord(ms, payload)
	case "compacted":
		// The turn resumes with a fresh request on the compacted history.
		p.setTrigger(ms, line.Timestamp)
	case "response_item":
		p.onResponseItem(ms, line.Timestamp, payload)
	case "event_msg":
		p.onEvent(ms, line.Timestamp, payload)
	}
}

func (p *timingParser) onEvent(ms int64, ts string, payload *timingPayload) {
	switch payload.Type {
	case "task_started":
		p.turn = turnState{id: payload.TurnID, startMs: ms, firstIdx: -1}
		p.resetResponseState()
		p.setTrigger(ms, ts)
	case "user_message":
		p.setTrigger(ms, ts)
	case "token_count":
		p.onTokenCount(ms, ts, payload)
	case "task_complete":
		p.applyTurnFirstToken(payload)
		p.endTurn()
	case "turn_aborted":
		p.endTurn()
	}
}

func (p *timingParser) onResponseItem(ms int64, ts string, payload *timingPayload) {
	switch {
	case isTriggerItem(payload):
		if strings.HasSuffix(payload.Type, "_output") {
			delete(p.openCalls, payload.CallID)
			if p.draft != nil {
				p.draft.toolOutputSince = true
			}
		}
		p.setTrigger(ms, ts)
	case isOutputItem(payload):
		p.onOutputItem(ms, payload)
	}
}

// isTriggerItem reports input the next model request carries: user text, a
// message from another agent, or a tool's output.
func isTriggerItem(payload *timingPayload) bool {
	switch payload.Type {
	case "message":
		return payload.Role == "user"
	case "agent_message":
		return true
	default:
		return strings.HasSuffix(payload.Type, "_output")
	}
}

// isOutputItem reports an item the model generated: reasoning, assistant
// text, or any tool call kind (function, custom, shell, web/tool search).
func isOutputItem(payload *timingPayload) bool {
	switch payload.Type {
	case "message":
		return payload.Role == "assistant"
	case "reasoning":
		return true
	default:
		return strings.HasSuffix(payload.Type, "_call")
	}
}

func (p *timingParser) onOutputItem(ms int64, payload *timingPayload) {
	if p.draft == nil {
		// The first item of a new response claims the newest trigger. Every
		// earlier tool call has its output by now, or the request would not
		// have been sent; a record left unconfirmed is no longer awaited.
		draft := &responseDraft{}
		if p.trigger != nil {
			draft.start = *p.trigger
			p.trigger = nil
		}
		p.draft = draft
		clear(p.openCalls)
		p.awaitingCount = false
	}
	p.draft.lastItemMs = ms
	if payload.CallID != "" {
		p.openCalls[payload.CallID] = true
	}
}

// onUsageRecord completes the streaming response: the record is written right
// after the response ends, before its tools run.
func (p *timingParser) onUsageRecord(ms int64, payload *timingPayload) {
	if payload.ResponseID == "" || payload.Usage == nil {
		return
	}
	p.complete(payload.ResponseID, ms, payload.Usage)
	p.awaitingCount = true
}

// onTokenCount completes the streaming response unless a usage record already
// did. Codex re-emits token_count with an unchanged cumulative total (rate
// limit refreshes), so only a changed total is a new response.
func (p *timingParser) onTokenCount(ms int64, ts string, payload *timingPayload) {
	info := payload.Info
	if info == nil || info.LastTokenUsage == nil {
		return
	}
	if total := info.TotalTokenUsage; total != nil && total.TotalTokens != nil {
		if p.lastTotal != nil && *p.lastTotal == *total.TotalTokens {
			return
		}
		p.lastTotal = total.TotalTokens
	}
	if p.awaitingCount {
		p.awaitingCount = false
		return
	}
	// Without any item since the previous response this is a repeat whose
	// total could not be compared (cut tail, missing total), not a response.
	if p.draft == nil {
		return
	}
	completedMs := ms
	if p.draft.toolOutputSince && p.draft.lastItemMs > 0 {
		completedMs = p.draft.lastItemMs
	}
	p.complete(tokenCountIDPrefix+ts, completedMs, info.LastTokenUsage)
}

func (p *timingParser) complete(id string, completedMs int64, usage *timingTokenUsage) {
	draft := p.draft
	p.draft = nil
	if p.seen[id] {
		return
	}
	p.seen[id] = true
	var start requestTrigger
	switch {
	case draft != nil:
		start = draft.start
		// Only a response that streamed items can hold the turn's first token.
		if p.turn.startMs > 0 && p.turn.firstIdx < 0 {
			p.turn.firstIdx = len(p.out)
		}
	case p.trigger != nil:
		// A recorded response without items is a context compaction request,
		// sent right after the newest trigger.
		start = *p.trigger
		p.trigger = nil
	}
	p.out = append(p.out, core.ResponseTiming{
		ID:           id,
		Model:        p.model,
		StartedMs:    start.ms,
		CompletedMs:  completedMs,
		InputTokens:  usage.InputTokens,
		OutputTokens: usage.OutputTokens,
	})
}

// applyTurnFirstToken places the turn-level first-token time on the turn's
// first response, only where it falls inside that response's span.
func (p *timingParser) applyTurnFirstToken(payload *timingPayload) {
	if payload.TimeToFirstTokenMs <= 0 || p.turn.firstIdx < 0 {
		return
	}
	if payload.TurnID != "" && p.turn.id != "" && payload.TurnID != p.turn.id {
		return
	}
	first := &p.out[p.turn.firstIdx]
	firstTokenMs := p.turn.startMs + payload.TimeToFirstTokenMs
	if firstTokenMs >= first.StartedMs && firstTokenMs <= first.CompletedMs {
		first.FirstTokenMs = firstTokenMs
	}
}

func (p *timingParser) setTrigger(ms int64, ts string) {
	if ms <= 0 {
		return
	}
	p.trigger = &requestTrigger{ms: ms, ts: ts}
}

// endTurn drops pending request state: nothing is in flight after a turn ends.
func (p *timingParser) endTurn() {
	p.turn = turnState{firstIdx: -1}
	p.resetResponseState()
}

func (p *timingParser) resetResponseState() {
	p.trigger = nil
	p.draft = nil
	p.awaitingCount = false
	clear(p.openCalls)
}

// appendInFlight adds the request still being served at the end of the
// rollout. Simplification: while any tool call of the latest response lacks
// its output, Codex is running tools and nothing counts as in flight, even if
// the model may still be streaming further items of that response.
func (p *timingParser) appendInFlight() {
	if len(p.openCalls) > 0 {
		return
	}
	start := p.trigger
	if start == nil && p.draft != nil && p.draft.start.ms > 0 {
		start = &p.draft.start
	}
	if start == nil {
		return
	}
	p.out = append(p.out, core.ResponseTiming{
		ID:        pendingIDPrefix + start.ts,
		Model:     p.model,
		StartedMs: start.ms,
	})
}

func parseTimestampMs(ts string) (int64, bool) {
	if ts == "" {
		return 0, false
	}
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return 0, false
	}
	return t.UnixMilli(), true
}

// leadingTimestampMs reads the top-level timestamp Codex writes as the first
// key of every rollout line, without decoding the (possibly huge) rest.
func leadingTimestampMs(line string) (int64, bool) {
	rest, ok := strings.CutPrefix(line, "{")
	if !ok {
		return 0, false
	}
	rest, ok = strings.CutPrefix(strings.TrimLeft(rest, " \t"), `"timestamp"`)
	if !ok {
		return 0, false
	}
	rest, ok = strings.CutPrefix(strings.TrimLeft(rest, " \t"), ":")
	if !ok {
		return 0, false
	}
	rest, ok = strings.CutPrefix(strings.TrimLeft(rest, " \t"), `"`)
	if !ok {
		return 0, false
	}
	end := strings.IndexByte(rest, '"')
	if end < 0 {
		return 0, false
	}
	return parseTimestampMs(rest[:end])
}

// ResolveResponseTimings makes the Codex provider a ResponseTimingProvider.
func (paneProfileProvider) ResolveResponseTimings(input provider.UsageResolveInput, sinceMs int64) []core.ResponseTiming {
	return resolveCodexTimings(input, sinceMs)
}

var _ provider.ResponseTimingProvider = Provider

func resolveCodexTimings(input provider.UsageResolveInput, sinceMs int64) []core.ResponseTiming {
	return ResolveResponseTimingsIn(codexHome(), provider.SessionID(input), input.Cwd, sinceMs)
}

// ResolveResponseTimingsIn reads the tail of the session's rollout back to
// sinceMs (plus a lookback margin) and returns responses completed since
// sinceMs together with any in-flight request. nil when no rollout resolves.
func ResolveResponseTimingsIn(home string, sessionID, cwd *string, sinceMs int64) []core.ResponseTiming {
	path := ResolveSessionFileIn(home, sessionID, cwd)
	if path == "" {
		return nil
	}
	cutoffMs := sinceMs - timingLookbackMs
	lines, err := fsutil.ReadTailLinesUntil(path, timingTailMaxBytes, func(line string) bool {
		ms, ok := leadingTimestampMs(line)
		return ok && ms < cutoffMs
	})
	if err != nil {
		return nil
	}
	// The rollout names its provider once, in session_meta; Codex's own
	// default is the OpenAI API.
	providerID := readSessionMeta(path).modelProvider
	if providerID == "" {
		providerID = "openai"
	}
	timings := ResponseTimingsFromLines(lines)
	kept := timings[:0]
	for _, t := range timings {
		if t.CompletedMs == 0 || t.CompletedMs >= sinceMs {
			t.Provider = providerID
			kept = append(kept, t)
		}
	}
	return kept
}
