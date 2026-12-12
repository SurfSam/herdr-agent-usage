/**
 * Per-response timing facts from OMP / stock Pi session jsonl.
 *
 * OMP appends an assistant message only after its response completes, with the
 * request start (message.timestamp), ttft, duration and completedAt. Nothing
 * is written while a request streams, so an in-flight request is inferred from
 * the newest request-triggering entry that has no assistant reply yet.
 *
 * Branches are deliberately ignored: timings describe requests that actually
 * happened, and responses on abandoned parentId branches were still served.
 * File order is append order, so the newest entry is always the live tip.
 *
 * OMP's task subagents write their own transcripts beside the session
 * (<session>/<Name>.jsonl); their requests count toward the pane, which is
 * how a gateway only subagents use (models.yml providers) shows up at all.
 */
package omp

import (
	"encoding/json"
	"io/fs"
	"math"
	"path/filepath"
	"strings"
	"time"

	"github.com/senna-lang/herdr-agent-usage/internal/core"
	"github.com/senna-lang/herdr-agent-usage/internal/fsutil"
	"github.com/senna-lang/herdr-agent-usage/internal/provider"
)

const (
	// timingTailMaxBytes caps how much of a transcript one timing read scans.
	timingTailMaxBytes = 32 << 20
	// timingLookbackMs keeps a request trigger written shortly before a
	// response inside the window, so in-flight detection and pairing hold.
	timingLookbackMs = int64(10 * time.Minute / time.Millisecond)
	// pendingIDPrefix marks a synthesized in-flight entry.
	pendingIDPrefix = "pending:"
)

// timingMessage extends assistantMessage with the stamps and content kinds the
// timing parser needs; user/toolResult entries decode into the same shape.
type timingMessage struct {
	assistantMessage
	ResponseID  string   `json:"responseId"`
	TTFT        *float64 `json:"ttft"`
	Duration    *float64 `json:"duration"`
	CompletedAt *int64   `json:"completedAt"`
	Content     []struct {
		Type string `json:"type"`
	} `json:"content"`
}

type timingLine struct {
	Type      string `json:"type"`
	ID        string `json:"id"`
	Timestamp string `json:"timestamp"`
	// Model is a model_change entry's "provider/model" selection.
	Model   string         `json:"model"`
	Message *timingMessage `json:"message"`
}

// splitModelSelector splits a model_change "provider/model" selection.
func splitModelSelector(selector string) (providerID, model string) {
	providerID, model, ok := strings.Cut(selector, "/")
	if !ok {
		return "", selector
	}
	return providerID, model
}

// lineTimestamp decodes only the line's ISO write time; used by the cheap
// tail-scan stop predicate.
type lineTimestamp struct {
	Timestamp string `json:"timestamp"`
}

func parseISOMs(value string) int64 {
	if value == "" {
		return 0
	}
	t, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return 0
	}
	return t.UnixMilli()
}

func offsetMs(base int64, deltaMs float64) int64 {
	return base + int64(math.Round(deltaMs))
}

// isRequestTrigger reports roles after which the harness sends a model
// request: the user prompt and harness-injected developer/custom messages.
// bashExecution (user-run shell commands) never triggers a request.
func isRequestTrigger(role string) bool {
	return role == "user" || role == "developer" || role == "custom"
}

func isFailedStop(stopReason string) bool {
	return stopReason == "aborted" || stopReason == "error"
}

// completedTiming maps one assistant entry; ok is false for failed rows that
// served no output (synthetic abort/error placeholders whose timestamp is the
// failure time, not a request start).
func completedTiming(line timingLine) (core.ResponseTiming, bool) {
	msg := line.Message
	var input, output float64
	if msg.Usage != nil {
		input = floatOrZero(msg.Usage.Input) + floatOrZero(msg.Usage.CacheRead) + floatOrZero(msg.Usage.CacheWrite)
		// output already includes reasoning; reasoningTokens is only a breakdown.
		output = floatOrZero(msg.Usage.Output)
	}
	if isFailedStop(msg.StopReason) && output <= 0 {
		return core.ResponseTiming{}, false
	}

	id := msg.ResponseID
	if id == "" {
		id = line.ID
	}
	timing := core.ResponseTiming{
		ID:           id,
		Provider:     msg.Provider,
		Model:        msg.Model,
		StartedMs:    msg.Timestamp,
		InputTokens:  input,
		OutputTokens: output,
	}
	if msg.Timestamp > 0 && msg.TTFT != nil && *msg.TTFT > 0 {
		timing.FirstTokenMs = offsetMs(msg.Timestamp, *msg.TTFT)
	}
	// Stock Pi may omit completedAt/duration; the line is written on
	// completion, so its ISO write time is the last-resort completion stamp.
	switch {
	case msg.CompletedAt != nil && *msg.CompletedAt > 0:
		timing.CompletedMs = *msg.CompletedAt
	case msg.Timestamp > 0 && msg.Duration != nil && *msg.Duration > 0:
		timing.CompletedMs = offsetMs(msg.Timestamp, *msg.Duration)
	default:
		timing.CompletedMs = parseISOMs(line.Timestamp)
	}
	return timing, true
}

func pendingTiming(line timingLine, providerID, model string) *core.ResponseTiming {
	started := line.Message.Timestamp
	if started <= 0 {
		started = parseISOMs(line.Timestamp)
	}
	return &core.ResponseTiming{ID: pendingIDPrefix + line.ID, Provider: providerID, Model: model, StartedMs: started}
}

func countToolCalls(msg *timingMessage) int {
	n := 0
	for _, item := range msg.Content {
		if item.Type == "toolCall" {
			n++
		}
	}
	return n
}

// ResponseTimingsFromLines maps session jsonl lines (file order) to response
// timings, oldest first. Completed responses come from assistant messages; a
// trailing in-flight request is appended when the newest request trigger (a
// user/developer/custom message, or the toolResult completing every tool call
// of the preceding assistant) has no assistant reply after it. The in-flight
// entry names the newest selected provider and model: the last model_change
// or assistant reply before it.
func ResponseTimingsFromLines(lines []string) []core.ResponseTiming {
	var (
		out                         []core.ResponseTiming
		seen                        = map[string]bool{}
		pending                     *core.ResponseTiming
		latestProvider, latestModel string
		// Tool results still owed by the newest assistant; the follow-up
		// request is sent only once the last one lands.
		awaitingResults int
	)
	for _, raw := range lines {
		isModelChange := strings.Contains(raw, `"model_change"`)
		if !isModelChange && !strings.Contains(raw, `"role"`) {
			continue
		}
		var line timingLine
		if json.Unmarshal([]byte(raw), &line) != nil {
			continue
		}
		if line.Type == "model_change" {
			if line.Model != "" {
				latestProvider, latestModel = splitModelSelector(line.Model)
			}
			continue
		}
		if line.Type != "message" || line.Message == nil {
			continue
		}
		msg := line.Message
		switch {
		case msg.Role == "assistant":
			pending = nil
			awaitingResults = 0
			if msg.Model != "" {
				latestProvider, latestModel = msg.Provider, msg.Model
			}
			if msg.StopReason == "toolUse" {
				awaitingResults = countToolCalls(msg)
			}
			timing, ok := completedTiming(line)
			if !ok || seen[timing.ID] {
				continue
			}
			seen[timing.ID] = true
			out = append(out, timing)
		case isRequestTrigger(msg.Role):
			// Keep the earliest unanswered trigger: a queued follow-up prompt
			// rides on the request already in flight.
			if pending == nil {
				pending = pendingTiming(line, latestProvider, latestModel)
			}
			awaitingResults = 0
		case msg.Role == "toolResult":
			if awaitingResults == 0 {
				continue
			}
			awaitingResults--
			if awaitingResults == 0 && pending == nil {
				pending = pendingTiming(line, latestProvider, latestModel)
			}
		}
	}
	if pending != nil {
		out = append(out, *pending)
	}
	return out
}

// timingStopBefore returns a tail-scan predicate that stops at the first line
// written before cutoffMs. Lines without a parseable ISO stamp never stop it.
func timingStopBefore(cutoffMs int64) func(string) bool {
	return func(raw string) bool {
		var stamp lineTimestamp
		if json.Unmarshal([]byte(raw), &stamp) != nil {
			return false
		}
		ms := parseISOMs(stamp.Timestamp)
		return ms > 0 && ms < cutoffMs
	}
}

// readResponseTimings reads the bounded transcript tail and drops responses
// that completed before sinceMs; in-flight entries are always kept. A trigger
// written more than timingLookbackMs before sinceMs falls outside the tail, so
// a session whose last entry is that old (stalled or killed mid-request) stops
// reporting a phantom in-flight request. ok is false when the transcript
// cannot be read.
func readResponseTimings(path string, sinceMs int64) (timings []core.ResponseTiming, ok bool) {
	path = expandHome(path)
	if path == "" {
		return nil, false
	}
	stop := func(string) bool { return false }
	if sinceMs > 0 {
		stop = timingStopBefore(sinceMs - timingLookbackMs)
	}
	lines, err := fsutil.ReadTailLinesUntil(path, timingTailMaxBytes, stop)
	if err != nil {
		return nil, false
	}
	all := ResponseTimingsFromLines(lines)
	timings = all[:0]
	for _, timing := range all {
		if timing.CompletedMs > 0 && timing.CompletedMs < sinceMs {
			continue
		}
		timings = append(timings, timing)
	}
	return timings, true
}

// resolveOMPTimings mirrors resolveOMPUsage's session resolution, then adds
// the session's subagent transcripts.
func resolveOMPTimings(input provider.UsageResolveInput, sinceMs int64) []core.ResponseTiming {
	path := SessionPathFromInput(input)
	timings, ok := readResponseTimings(path, sinceMs)
	switch {
	case ok:
	case path != "" && input.Cwd != nil:
		// Same exact-filename recovery as resolveOMPUsage for moved transcripts.
		path = FindOMPSessionForCwdByFilename(*input.Cwd, path)
		timings, ok = readResponseTimings(path, sinceMs)
	case path == "" && input.Session == nil && input.Cwd != nil:
		// ID-only sessions cannot be matched to a file; cwd's newest transcript
		// is used only when no session was reported at all.
		path = FindLatestOMPSessionForCwd(*input.Cwd)
		timings, ok = readResponseTimings(path, sinceMs)
	}
	if !ok {
		return nil
	}
	return append(timings, subagentTimings(path, sinceMs)...)
}

// subagentTimings reads the subagent transcripts OMP keeps in the folder
// named after the session file, nested subagents included. Transcripts last
// written before the lookback cannot hold a response in the window and are
// not opened.
func subagentTimings(sessionPath string, sinceMs int64) []core.ResponseTiming {
	dir := strings.TrimSuffix(expandHome(sessionPath), ".jsonl")
	cutoff := time.UnixMilli(sinceMs - timingLookbackMs)
	var out []core.ResponseTiming
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".jsonl") {
			return nil
		}
		if info, err := d.Info(); err != nil || info.ModTime().Before(cutoff) {
			return nil
		}
		timings, _ := readResponseTimings(path, sinceMs)
		out = append(out, timings...)
		return nil
	})
	return out
}

// resolvePiTimings mirrors resolvePiUsage's session resolution.
func resolvePiTimings(input provider.UsageResolveInput, sinceMs int64) []core.ResponseTiming {
	path := SessionPathFromInput(input)
	if path == "" && input.Cwd != nil {
		path = FindLatestPiSessionForCwd(*input.Cwd)
	}
	timings, _ := readResponseTimings(path, sinceMs)
	return timings
}
