/**
 * Response timings derived from a Claude Code transcript (jsonl).
 *
 * Claude Code writes one assistant entry per streamed content block; all
 * blocks of one response share message.id, and each entry's timestamp is when
 * that block finished streaming. Newer versions also write an "api-request"
 * entry when a request is sent, which the response's blocks reference via
 * requestRef.
 */
package claude

import (
	"cmp"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/senna-lang/herdr-agent-usage/internal/core"
	"github.com/senna-lang/herdr-agent-usage/internal/fsutil"
	"github.com/senna-lang/herdr-agent-usage/internal/provider"
)

const (
	// timingTailMaxBytes caps how much of a transcript one timing read scans.
	timingTailMaxBytes = 32 << 20
	// timingLookbackMs keeps request markers written shortly before sinceMs
	// in the scan, so a response completing inside the window still finds
	// its start.
	timingLookbackMs = 10 * 60 * 1000
	// syntheticModel marks assistant entries Claude Code wrote itself (API
	// errors, local notices): no model call produced them.
	syntheticModel = "<synthetic>"
	// anthropicProvider labels every Claude Code response's provider.
	anthropicProvider = "anthropic"
	// interruptMarker prefixes the user entry Claude Code writes when the
	// user cancels a turn.
	interruptMarker = "[Request interrupted by user"
	pendingIDPrefix = "pending:"
)

// timingEntry is the subset of a transcript entry the timing parser reads.
type timingEntry struct {
	Type               string   `json:"type"`
	Subtype            string   `json:"subtype"`
	ID                 string   `json:"id"`
	UUID               string   `json:"uuid"`
	ParentUUID         string   `json:"parentUuid"`
	Timestamp          string   `json:"timestamp"`
	QuerySource        string   `json:"querySource"`
	RequestRef         string   `json:"requestRef"`
	IsSidechain        bool     `json:"isSidechain"`
	IsAPIErrorMessage  bool     `json:"isApiErrorMessage"`
	ThinkingDurationMs *float64 `json:"thinkingDurationMs"`
	Params             *struct {
		Model string `json:"model"`
	} `json:"params"`
	Message *struct {
		ID      string        `json:"id"`
		Model   string        `json:"model"`
		Content contentBlocks `json:"content"`
		Usage   *struct {
			InputTokens              float64 `json:"input_tokens"`
			CacheReadInputTokens     float64 `json:"cache_read_input_tokens"`
			CacheCreationInputTokens float64 `json:"cache_creation_input_tokens"`
			OutputTokens             float64 `json:"output_tokens"`
		} `json:"usage"`
	} `json:"message"`
}

// contentBlocks is message.content reduced to block types. User entries may
// carry a plain string instead of blocks; that decodes as no blocks rather
// than failing the whole entry.
type contentBlocks []struct {
	Type string `json:"type"`
}

func (c *contentBlocks) UnmarshalJSON(data []byte) error {
	if len(data) == 0 || data[0] != '[' {
		*c = nil
		return nil
	}
	var blocks []struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(data, &blocks); err != nil {
		return err
	}
	*c = blocks
	return nil
}

// apiRequest is one "api-request" marker: a request Claude Code sent.
type apiRequest struct {
	id          string
	querySource string
	model       string
	sentMs      int64
	order       int
}

// responseGroup collects the block entries of one assistant message.
type responseGroup struct {
	messageID   string
	model       string
	order       int
	requestRef  string
	firstMs     int64
	firstUUID   string
	firstParent string
	// firstThinkingMs is the thinking duration of the earliest block when
	// that block is a thinking block; 0 otherwise.
	firstThinkingMs float64
	completedMs     int64
	inputTokens     float64
	outputTokens    float64
}

// timingParse holds everything ResponseTimingsFromLines learns in one pass;
// starts and in-flight detection need the whole tail before they resolve.
type timingParse struct {
	entryTimes   map[string]int64  // uuid -> timestamp, for parentUuid walks
	entryParent  map[string]string // uuid -> parentUuid
	entryMessage map[string]string // uuid -> assistant message.id
	requests     []apiRequest
	answered     map[string]bool // api-request ids some assistant entry references
	groups       map[string]*responseGroup
	// turnEnds are main-thread events after which no earlier request can
	// still be streaming: turn_duration, API error entries, user interrupts.
	turnEnds []int64
}

// ResponseTimingsFromLines maps transcript lines to per-response timings, in
// file order.
//
// A response is the group of assistant entries sharing message.id: it
// completes at its latest block, starts at its api-request marker (or, when
// the transcript has none, at the entry that triggered it), and records a
// first token only when its first block is a thinking block with a duration.
// An api-request nothing answered is reported in flight unless the main
// thread moved on after it.
func ResponseTimingsFromLines(lines []string) []core.ResponseTiming {
	p := timingParse{
		entryTimes:   map[string]int64{},
		entryParent:  map[string]string{},
		entryMessage: map[string]string{},
		answered:     map[string]bool{},
		groups:       map[string]*responseGroup{},
	}
	for i, line := range lines {
		p.add(i, line)
	}
	return p.timings()
}

func (p *timingParse) add(order int, line string) {
	var e timingEntry
	if err := json.Unmarshal([]byte(line), &e); err != nil {
		return
	}
	ts := parseTimestampMs(e.Timestamp)
	if e.UUID != "" {
		if ts > 0 {
			p.entryTimes[e.UUID] = ts
		}
		p.entryParent[e.UUID] = e.ParentUUID
	}
	switch e.Type {
	case "api-request":
		if e.ID == "" || ts == 0 {
			return
		}
		model := ""
		if e.Params != nil {
			model = e.Params.Model
		}
		p.requests = append(p.requests, apiRequest{
			id: e.ID, querySource: e.QuerySource, model: model, sentMs: ts, order: order,
		})
	case "assistant":
		p.addAssistant(order, ts, e)
	case "user":
		if !e.IsSidechain && ts > 0 && strings.Contains(line, interruptMarker) && isInterrupt(line) {
			p.turnEnds = append(p.turnEnds, ts)
		}
	case "system":
		if e.Subtype == "turn_duration" && !e.IsSidechain && ts > 0 {
			p.turnEnds = append(p.turnEnds, ts)
		}
	}
}

func (p *timingParse) addAssistant(order int, ts int64, e timingEntry) {
	if e.RequestRef != "" {
		// Even a synthetic entry answers its request: it settled, just
		// without a model response.
		p.answered[e.RequestRef] = true
	}
	if e.Message == nil {
		return
	}
	if e.Message.Model == syntheticModel || e.IsAPIErrorMessage {
		if !e.IsSidechain && ts > 0 {
			p.turnEnds = append(p.turnEnds, ts)
		}
		return
	}
	if e.Message.ID == "" || ts == 0 {
		return
	}
	if e.UUID != "" {
		p.entryMessage[e.UUID] = e.Message.ID
	}
	g := p.groups[e.Message.ID]
	if g == nil {
		g = &responseGroup{messageID: e.Message.ID, order: order}
		p.groups[e.Message.ID] = g
	}
	g.absorb(ts, e)
}

// absorb merges one block entry into the group. Blocks of a response may be
// written out of order around parallel requests, so the earliest timestamp,
// not the first line, identifies the first block.
func (g *responseGroup) absorb(ts int64, e timingEntry) {
	if g.model == "" {
		g.model = e.Message.Model
	}
	if g.requestRef == "" {
		g.requestRef = e.RequestRef
	}
	if g.firstMs == 0 || ts < g.firstMs {
		g.firstMs = ts
		g.firstUUID = e.UUID
		g.firstParent = e.ParentUUID
		g.firstThinkingMs = 0
		if isThinkingBlock(e) && e.ThinkingDurationMs != nil && *e.ThinkingDurationMs > 0 {
			g.firstThinkingMs = *e.ThinkingDurationMs
		}
	}
	g.completedMs = max(g.completedMs, ts)
	// Every block carries the response's final usage; max guards against a
	// block written before the counts settled.
	if u := e.Message.Usage; u != nil {
		g.inputTokens = max(g.inputTokens, u.InputTokens+u.CacheReadInputTokens+u.CacheCreationInputTokens)
		g.outputTokens = max(g.outputTokens, u.OutputTokens)
	}
}

func isThinkingBlock(e timingEntry) bool {
	content := e.Message.Content
	return len(content) > 0 && content[0].Type == "thinking"
}

// isInterrupt reports whether a user entry is Claude Code's cancel notice
// rather than text that merely quotes it (a tool result, say).
func isInterrupt(line string) bool {
	var u struct {
		Message *struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal([]byte(line), &u) != nil || u.Message == nil {
		return false
	}
	var text string
	if json.Unmarshal(u.Message.Content, &text) == nil {
		return strings.HasPrefix(text, interruptMarker)
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(u.Message.Content, &blocks) != nil {
		return false
	}
	for _, b := range blocks {
		if b.Type == "text" && strings.HasPrefix(b.Text, interruptMarker) {
			return true
		}
	}
	return false
}

// ordered pairs a timing with the transcript line it first appeared on.
type ordered struct {
	order  int
	timing core.ResponseTiming
}

func (p *timingParse) timings() []core.ResponseTiming {
	sentByID := make(map[string]int64, len(p.requests))
	for _, r := range p.requests {
		sentByID[r.id] = r.sentMs
	}
	var out []ordered
	for _, g := range p.groups {
		out = append(out, ordered{order: g.order, timing: p.completedTiming(g, sentByID)})
	}
	for _, r := range p.requests {
		if p.inFlight(r) {
			out = append(out, ordered{order: r.order, timing: core.ResponseTiming{
				ID: pendingIDPrefix + r.id, Model: r.model, StartedMs: r.sentMs,
			}})
		}
	}
	if len(out) == 0 {
		return nil
	}
	slices.SortFunc(out, func(a, b ordered) int { return cmp.Compare(a.order, b.order) })
	timings := make([]core.ResponseTiming, len(out))
	for i, o := range out {
		timings[i] = o.timing
	}
	return timings
}

func (p *timingParse) completedTiming(g *responseGroup, sentByID map[string]int64) core.ResponseTiming {
	started := sentByID[g.requestRef]
	if started == 0 {
		started = p.triggerTime(g)
	}
	var firstToken int64
	// Thinking streams from the response's first token, so its finish stamp
	// minus its duration is the first token. Text and tool blocks record only
	// their finish, which says nothing about when output began.
	if g.firstThinkingMs > 0 {
		firstToken = g.firstMs - int64(g.firstThinkingMs)
	}
	return core.ResponseTiming{
		ID:           g.messageID,
		Model:        g.model,
		StartedMs:    started,
		FirstTokenMs: firstToken,
		CompletedMs:  g.completedMs,
		InputTokens:  g.inputTokens,
		OutputTokens: g.outputTokens,
	}
}

// triggerTime is the timestamp of the entry that prompted the response (a
// user prompt or tool result): the first block's parent, skipping parents
// that are blocks of the same response. 0 when the parent fell outside the
// scanned tail.
func (p *timingParse) triggerTime(g *responseGroup) int64 {
	parent := g.firstParent
	// Bounded by the map size so a malformed parent cycle cannot spin.
	for range len(p.entryMessage) + 1 {
		if parent == "" || p.entryMessage[parent] != g.messageID {
			break
		}
		parent = p.entryParent[parent]
	}
	if parent == "" {
		return 0
	}
	return p.entryTimes[parent]
}

// inFlight reports an unanswered request that nothing later superseded: a
// later answered request from the same query source means this one was
// retried or abandoned, and a later main-thread turn end means the turn it
// belonged to is over.
func (p *timingParse) inFlight(r apiRequest) bool {
	if p.answered[r.id] {
		return false
	}
	for _, other := range p.requests {
		if other.querySource == r.querySource && other.sentMs > r.sentMs && p.answered[other.id] {
			return false
		}
	}
	for _, end := range p.turnEnds {
		if end > r.sentMs {
			return false
		}
	}
	return true
}

func parseTimestampMs(s string) int64 {
	if s == "" {
		return 0
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return 0
	}
	return t.UnixMilli()
}

// ResolveResponseTimings makes the Claude provider a ResponseTimingProvider.
func (paneProfileProvider) ResolveResponseTimings(input provider.UsageResolveInput, sinceMs int64) []core.ResponseTiming {
	return resolveClaudeTimings(input, sinceMs)
}

var _ provider.ResponseTimingProvider = Provider

func resolveClaudeTimings(input provider.UsageResolveInput, sinceMs int64) []core.ResponseTiming {
	session := input.Session
	if session == nil || session.Kind != "id" || session.Value == "" {
		return nil
	}
	return ResolveResponseTimingsForSession(session.Value, sinceMs)
}

// ResolveResponseTimingsForSession reads the session transcript's tail back
// to sinceMs (minus a lookback margin) and maps it to response timings. Nil
// when the transcript cannot be found or read.
func ResolveResponseTimingsForSession(sessionID string, sinceMs int64) []core.ResponseTiming {
	path := ResolveTranscriptPathForSession(sessionID)
	if path == "" {
		return nil
	}
	cutoff := sinceMs - timingLookbackMs
	lines, err := fsutil.ReadTailLinesUntil(path, timingTailMaxBytes, func(line string) bool {
		return lineOlderThan(line, cutoff)
	})
	if err != nil {
		return nil
	}
	timings := ResponseTimingsFromLines(lines)
	kept := timings[:0]
	for _, t := range timings {
		if t.CompletedMs == 0 || t.CompletedMs >= sinceMs {
			// Claude Code transcripts name no provider; it speaks the Anthropic API.
			t.Provider = anthropicProvider
			kept = append(kept, t)
		}
	}
	if len(kept) == 0 {
		return nil
	}
	return kept
}

// lineOlderThan is the tail scan's stop test. It decodes only the timestamp;
// lines without one (metadata, request blobs) never stop the scan.
func lineOlderThan(line string, cutoffMs int64) bool {
	var stamp struct {
		Timestamp string `json:"timestamp"`
	}
	if json.Unmarshal([]byte(line), &stamp) != nil {
		return false
	}
	ts := parseTimestampMs(stamp.Timestamp)
	return ts > 0 && ts < cutoffMs
}
