package opencode

import (
	"database/sql"
	"encoding/json"
	"strings"

	"github.com/senna-lang/herdr-agent-usage/internal/core"
	"github.com/senna-lang/herdr-agent-usage/internal/provider"
)

// TimingMessageRow is one assistant `message` row (id, row time_created, data JSON).
type TimingMessageRow struct {
	ID          string
	TimeCreated int64
	Data        string
}

// TimingPartRow is one `part` row (message_id, data JSON).
type TimingPartRow struct {
	MessageID string
	Data      string
}

type timingMessageData struct {
	Role       string `json:"role"`
	ProviderID string `json:"providerID"`
	ModelID    string `json:"modelID"`
	Time       struct {
		Created   int64 `json:"created"`
		Completed int64 `json:"completed"`
	} `json:"time"`
	Error  json.RawMessage `json:"error"`
	Tokens struct {
		Input     float64 `json:"input"`
		Output    float64 `json:"output"`
		Reasoning float64 `json:"reasoning"`
		Cache     struct {
			Read  float64 `json:"read"`
			Write float64 `json:"write"`
		} `json:"cache"`
	} `json:"tokens"`
}

type timingPartData struct {
	Type string `json:"type"`
	Time struct {
		Start int64 `json:"start"`
	} `json:"time"`
}

// ResponseTimingsFromRows maps assistant messages (one per model call) and
// their parts to response timings, in message order.
//
// FirstTokenMs is the earliest text/reasoning part start at or after the
// request start; tool/step parts are not streamed output and are ignored.
// A message without time.completed but with error was aborted/failed and is
// omitted rather than reported as in flight.
func ResponseTimingsFromRows(messages []TimingMessageRow, parts []TimingPartRow) []core.ResponseTiming {
	starts := make(map[string][]int64)
	for _, p := range parts {
		var d timingPartData
		if json.Unmarshal([]byte(p.Data), &d) != nil || d.Time.Start <= 0 {
			continue
		}
		if d.Type != "text" && d.Type != "reasoning" {
			continue
		}
		starts[p.MessageID] = append(starts[p.MessageID], d.Time.Start)
	}

	var out []core.ResponseTiming
	seen := make(map[string]bool, len(messages))
	for _, m := range messages {
		if seen[m.ID] {
			continue
		}
		var d timingMessageData
		if json.Unmarshal([]byte(m.Data), &d) != nil || d.Role != "assistant" {
			continue
		}
		hasError := len(d.Error) > 0 && string(d.Error) != "null"
		if d.Time.Completed <= 0 && hasError {
			continue
		}
		seen[m.ID] = true
		t := core.ResponseTiming{
			ID:           m.ID,
			Provider:     d.ProviderID,
			Model:        d.ModelID,
			StartedMs:    d.Time.Created,
			InputTokens:  d.Tokens.Input + d.Tokens.Cache.Read + d.Tokens.Cache.Write,
			OutputTokens: d.Tokens.Output + d.Tokens.Reasoning,
		}
		if t.StartedMs <= 0 {
			t.StartedMs = m.TimeCreated
		}
		if d.Time.Completed > 0 {
			t.CompletedMs = d.Time.Completed
		}
		for _, s := range starts[m.ID] {
			if s < t.StartedMs {
				continue
			}
			if t.FirstTokenMs == 0 || s < t.FirstTokenMs {
				t.FirstTokenMs = s
			}
		}
		out = append(out, t)
	}
	return out
}

// ResolveResponseTimings makes the OpenCode provider a ResponseTimingProvider.
func (paneProfileProvider) ResolveResponseTimings(input provider.UsageResolveInput, sinceMs int64) []core.ResponseTiming {
	return resolveOpenCodeTimings(input, sinceMs)
}

var _ provider.ResponseTimingProvider = Provider

func resolveOpenCodeTimings(input provider.UsageResolveInput, sinceMs int64) []core.ResponseTiming {
	dbPath := ResolveOpenCodeDBPath()
	if dbPath == "" {
		return nil
	}
	db, err := openReadonlyDB(dbPath)
	if err != nil {
		return nil
	}
	defer db.Close()
	id := resolveSessionID(db, provider.SessionID(input), input.Cwd)
	if id == "" {
		return nil
	}
	return responseTimingsForSession(db, id, sinceMs)
}

func responseTimingsForSession(db *sql.DB, sessionID string, sinceMs int64) []core.ResponseTiming {
	rows, err := db.Query(`
		SELECT id, time_created, data FROM message
		WHERE session_id = ?
		  AND json_valid(data)
		  AND json_extract(data, '$.role') = 'assistant'
		  AND (json_extract(data, '$.time.completed') IS NULL
		       OR json_extract(data, '$.time.completed') >= ?)
		ORDER BY COALESCE(json_extract(data, '$.time.created'), time_created), id`,
		sessionID, sinceMs)
	if err != nil {
		return nil
	}
	var msgs []TimingMessageRow
	for rows.Next() {
		var m TimingMessageRow
		if rows.Scan(&m.ID, &m.TimeCreated, &m.Data) == nil {
			msgs = append(msgs, m)
		}
	}
	rows.Close()
	if len(msgs) == 0 {
		return []core.ResponseTiming{}
	}
	return ResponseTimingsFromRows(msgs, partsForMessages(db, sessionID, msgs))
}

// partsForMessages returns text/reasoning parts of msgs; nil when the `part`
// table is absent (older DBs), leaving FirstTokenMs unknown.
func partsForMessages(db *sql.DB, sessionID string, msgs []TimingMessageRow) []TimingPartRow {
	var hasPart int
	_ = db.QueryRow(`SELECT 1 FROM sqlite_master WHERE type='table' AND name='part' LIMIT 1`).Scan(&hasPart)
	if hasPart != 1 {
		return nil
	}
	args := make([]any, 0, len(msgs)+1)
	args = append(args, sessionID)
	for _, m := range msgs {
		args = append(args, m.ID)
	}
	rows, err := db.Query(`
		SELECT message_id, data FROM part
		WHERE session_id = ?
		  AND message_id IN (?`+strings.Repeat(",?", len(msgs)-1)+`)
		  AND json_valid(data)
		  AND json_extract(data, '$.type') IN ('text', 'reasoning')`, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []TimingPartRow
	for rows.Next() {
		var p TimingPartRow
		if rows.Scan(&p.MessageID, &p.Data) == nil {
			out = append(out, p)
		}
	}
	return out
}
