/**
 * Tests for the throughput aggregation, its panel block, and its v1 report.
 */
package limits

import (
	"encoding/json"
	"math"
	"sort"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/senna-lang/herdr-agent-usage/internal/core"
)

const tpNow = int64(1_800_000_000_000)

// done builds a completed response that finished agoMs before tpNow.
func done(id, model string, agoMs, ttftMs, durationMs int64, in, out float64) core.ResponseTiming {
	completed := tpNow - agoMs
	started := completed - durationMs
	r := core.ResponseTiming{ID: id, Model: model, StartedMs: started, CompletedMs: completed, InputTokens: in, OutputTokens: out}
	if ttftMs >= 0 {
		r.FirstTokenMs = started + ttftMs
	}
	return r
}

// via stamps the API provider that served a response.
func via(providerID string, r core.ResponseTiming) core.ResponseTiming {
	r.Provider = providerID
	return r
}

func pane(agent, status string, timings ...core.ResponseTiming) PaneResponseTimings {
	return PaneResponseTimings{Pane: OpenPaneSnapshot{PaneID: agent + "-pane", Agent: agent, Status: status}, Timings: timings}
}

func approx(t *testing.T, name string, got *float64, want float64) {
	t.Helper()
	if got == nil || math.Abs(*got-want) > 1e-6 {
		t.Fatalf("%s = %v, want %v", name, deref(got), want)
	}
}

func deref(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

func TestSummarizeThroughput_Figures(t *testing.T) {
	s := SummarizeThroughput([]PaneResponseTimings{pane("claude", "idle",
		// 1s TTFT, 3s total: 200 tokens over 2s of generation, 10k prompt in 1s.
		done("a", "opus", 60_000, 1_000, 3_000, 10_000, 200),
		// 3s TTFT, 5s total: 400 tokens over 2s, 30k prompt in 3s.
		done("b", "opus", 30_000, 3_000, 5_000, 30_000, 400),
		// No first-token stamp: output rate falls back to the whole 4s; no
		// TTFT, no input rate contribution.
		done("c", "haiku", 10_000, -1, 4_000, 5_000, 100),
	)}, tpNow)
	if s == nil || len(s.Providers) != 1 {
		t.Fatalf("summary = %+v, want one provider", s)
	}
	p := s.Providers[0]
	if p.Provider != "claude" {
		t.Fatalf("a response naming no provider is filed under its agent, got %q", p.Provider)
	}
	if s.Requests != 3 || p.Requests != 3 || p.OutputTokens != 700 || p.InputTokens != 45_000 {
		t.Fatalf("totals = %d/%d reqs, %v out, %v in", s.Requests, p.Requests, p.OutputTokens, p.InputTokens)
	}
	approx(t, "median TTFT", p.TTFTMs, 2_000)
	approx(t, "median response", p.ResponseMs, 4_000)
	approx(t, "output rate", p.OutputRate, 700.0/8)  // (200+400+100) tokens / (2+2+4) s
	approx(t, "input rate", p.InputRate, 40_000.0/4) // only responses with TTFT
	if len(p.Models) != 2 || p.Models[0].Model != "opus" || p.Models[0].Requests != 2 {
		t.Fatalf("models = %+v", p.Models)
	}
	if p.Models[1].TTFTMs != nil || p.Models[1].InputRate != nil {
		t.Fatalf("haiku recorded no first token, got TTFT %v input rate %v", deref(p.Models[1].TTFTMs), deref(p.Models[1].InputRate))
	}
}

func TestSummarizeThroughput_SplitsByProvider(t *testing.T) {
	s := SummarizeThroughput([]PaneResponseTimings{
		pane("claude", "working",
			via("anthropic", done("a", "opus", 60_000, 1_000, 3_000, 10_000, 200)),
			via("anthropic", core.ResponseTiming{ID: "pa", StartedMs: tpNow - 1_000})),
		// One OMP pane served by two providers: its own model and a gateway
		// its subagents use. Provider ids are matched case-insensitively.
		pane("omp", "working",
			via("Anthropic", done("b", "haiku", 30_000, 500, 1_500, 5_000, 300)),
			via("sipgate", done("c", "sipgate-coding-plus", 20_000, 300, 900, 4_000, 50)),
			via("sipgate", core.ResponseTiming{ID: "pc", StartedMs: tpNow - 2_000}),
			via("sipgate", core.ResponseTiming{ID: "pd", StartedMs: tpNow - 3_000})),
	}, tpNow)
	if s == nil || s.Requests != 3 || s.Active != 3 {
		t.Fatalf("summary = %+v, want 3 completed and 3 in flight", s)
	}
	type row struct {
		name         string
		reqs, active int
		models       int
		outputTokens float64
		medianTTFTMs float64
	}
	want := []row{{"anthropic", 2, 1, 2, 500, 750}, {"sipgate", 1, 2, 1, 50, 300}}
	if len(s.Providers) != len(want) {
		t.Fatalf("providers = %+v", s.Providers)
	}
	for i, w := range want {
		p := s.Providers[i]
		if p.Provider != w.name || p.Requests != w.reqs || p.Active != w.active || len(p.Models) != w.models || p.OutputTokens != w.outputTokens {
			t.Fatalf("provider %d = %+v, want %+v", i, p, w)
		}
		approx(t, w.name+" TTFT", p.TTFTMs, w.medianTTFTMs)
	}
}

func TestSummarizeThroughput_WindowAndBuckets(t *testing.T) {
	s := SummarizeThroughput([]PaneResponseTimings{pane("omp", "",
		done("old", "m", 61*60_000, 100, 1_000, 1, 999), // before the window
		done("first", "m", 59*60_000, 100, 1_000, 1, 10),
		done("last", "m", 1_000, 100, 1_000, 1, 20),
		done("skew", "m", -2_000, 100, 1_000, 1, 5), // stamped after now
	)}, tpNow)
	if s.Requests != 3 {
		t.Fatalf("requests = %d, want the 3 inside the window", s.Requests)
	}
	buckets := s.Providers[0].Buckets
	if len(buckets) != ThroughputWindowMinutes/ThroughputBucketMinutes {
		t.Fatalf("buckets = %d", len(buckets))
	}
	if buckets[0] != 10 || buckets[len(buckets)-1] != 25 {
		t.Fatalf("buckets = %v, want the first in bucket 0 and the newest two in the last", buckets)
	}
}

func TestSummarizeThroughput_ActiveRequests(t *testing.T) {
	inFlight := func(id string, agoMs int64) core.ResponseTiming {
		return core.ResponseTiming{ID: id, StartedMs: tpNow - agoMs}
	}
	s := SummarizeThroughput([]PaneResponseTimings{
		pane("claude", "working", inFlight("w1", 20*60_000)), // status beats age
		pane("claude", "idle", inFlight("i1", 1_000)),        // an idle agent has nothing out
		pane("codex", "", inFlight("u1", 60_000), inFlight("u2", 11*60_000)),
		pane("codex", "", inFlight("u1", 60_000)), // same session seen by a second pane
	}, tpNow)
	if s == nil || s.Active != 2 || s.Requests != 0 {
		t.Fatalf("summary = %+v, want 2 active and no completed requests", s)
	}
	if len(s.Providers) != 2 || s.Providers[0].Provider != "claude" || s.Providers[0].Active != 1 ||
		s.Providers[1].Provider != "codex" || s.Providers[1].Active != 1 {
		t.Fatalf("providers = %+v, want claude and codex with one request each", s.Providers)
	}
}

func TestSummarizeThroughput_DedupesSharedSessions(t *testing.T) {
	r := done("same", "m", 1_000, 100, 1_000, 10, 10)
	s := SummarizeThroughput([]PaneResponseTimings{pane("omp", "", r), pane("omp", "", r), pane("pi", "", r)}, tpNow)
	if s.Requests != 2 {
		t.Fatalf("requests = %d, want one per agent", s.Requests)
	}
}

func TestSummarizeThroughput_NilWithoutData(t *testing.T) {
	if s := SummarizeThroughput(nil, tpNow); s != nil {
		t.Fatalf("summary = %+v", s)
	}
	stale := core.ResponseTiming{ID: "x", StartedMs: tpNow - 30*60_000}
	if s := SummarizeThroughput([]PaneResponseTimings{pane("codex", "", stale)}, tpNow); s != nil {
		t.Fatalf("an abandoned request alone must show nothing, got %+v", s)
	}
}

// sampleThroughput spans three providers: anthropic with two models (one of
// them in flight), and sipgate and openai with one each.
func sampleThroughput() ThroughputSummary {
	return *SummarizeThroughput([]PaneResponseTimings{
		pane("claude", "working",
			via("anthropic", done("a", "claude-opus-5-5", 60_000, 1_200, 3_200, 50_000, 900)),
			via("anthropic", core.ResponseTiming{ID: "p", StartedMs: tpNow - 1_000})),
		pane("omp", "working",
			via("anthropic", done("h", "claude-haiku-4-5", 90_000, 600, 1_600, 20_000, 250)),
			via("sipgate", done("s", "sipgate-coding-plus", 45_000, 300, 900, 6_000, 120))),
		pane("codex", "working", via("openai", done("b", "gpt-5.6-sol", 30_000, 400, 1_100, 9_000, 300))),
	}, tpNow)
}

func TestFormatThroughput_Tiers(t *testing.T) {
	s := sampleThroughput()
	layout := PanelLayout{Columns: 60}
	block := throughputBlock(s, layout)
	rich := strings.Join(block.rich(), "\n")
	for _, want := range []string{
		"Throughput · 1h · 4 reqs   ● 1 active",
		"anthropic · 2 reqs   ● 1 active", "TTFT", "out tok/s", "in tok/s", "response", "1.1k out",
		"model", "claude-opus-5-5", "claude-haiku-4-5", // several models: a table
		"openai · gpt-5.6-sol · 1 req   idle", // one model: named in the header
		"sipgate · sipgate-coding-plus · 1 req   idle",
	} {
		if !strings.Contains(rich, want) {
			t.Fatalf("rich block lacks %q:\n%s", want, rich)
		}
	}
	if a, o := strings.Index(rich, "anthropic"), strings.Index(rich, "openai"); a > o {
		t.Fatalf("providers must be busiest first:\n%s", rich)
	}

	slim := strings.Join(block.richSlim(), "\n")
	if strings.Count(slim, "tokens") != 3 || strings.Contains(slim, "claude-haiku-4-5") {
		t.Fatalf("slim block keeps every provider's tiles but no model table:\n%s", slim)
	}

	compact := block.compact()
	if len(compact) != 4 || compact[0] != "Throughput · 1h" || !strings.HasPrefix(compact[1], "  anthropic ● 1  900ms · ") ||
		!strings.HasPrefix(compact[2], "  openai  ") || strings.Contains(strings.Join(compact, "\n"), "TTFT") {
		t.Fatalf("compact block:\n%s", strings.Join(compact, "\n"))
	}

	narrow := strings.Join(throughputBlock(s, PanelLayout{Columns: 44}).rich(), "\n")
	if !strings.Contains(narrow, "TTFT      out/s     in/s      resp") {
		t.Fatalf("narrow tiles must use the short labels:\n%s", narrow)
	}
	full := FormatUsagePanel(nil, nil, tpNow, PanelLayout{Columns: 60, Rows: 9999, Throughput: &s})
	if !strings.Contains(full, "sipgate · sipgate-coding-plus") {
		t.Fatalf("the panel renders the throughput block:\n%s", full)
	}
}

func TestFormatUsagePanel_ThroughputFitsNarrowPanes(t *testing.T) {
	s := sampleThroughput()
	for _, cols := range []int{24, 32, 36, 44, 80} {
		text := FormatUsagePanel(nil, nil, tpNow, PanelLayout{Columns: cols, Rows: 9999, Throughput: &s})
		for _, line := range strings.Split(text, "\n") {
			// The footer rule has its own 16-column floor; every throughput
			// line (gutter included) must fit the pane.
			if strings.HasPrefix(strings.TrimSpace(line), ruleChar) {
				continue
			}
			if w := utf8.RuneCountInString(line); w > cols {
				t.Fatalf("cols=%d line %q is %d wide", cols, line, w)
			}
		}
	}
}

func TestFormatThroughput_MissingFiguresReadAsDash(t *testing.T) {
	s := *SummarizeThroughput([]PaneResponseTimings{pane("omp", "",
		core.ResponseTiming{ID: "x", Model: "m", CompletedMs: tpNow - 1_000, OutputTokens: 5})}, tpNow)
	text := strings.Join(throughputRichBlock(s, PanelLayout{Columns: 60}, true), "\n")
	if strings.Count(text, missingValue) < 4 {
		t.Fatalf("unrecorded timings must print %q:\n%s", missingValue, text)
	}
}

func TestFormatLatencyAndRate(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	cases := map[string]string{
		formatLatency(f(850)):         "850ms",
		formatLatency(f(1_240)):       "1.2s",
		formatLatency(f(14_400)):      "14s",
		formatLatency(f(125_000)):     "2m05s",
		formatLatency(nil):            missingValue,
		formatTokenRate(f(8.44)):      "8.4",
		formatTokenRate(f(446.2)):     "446",
		formatTokenRate(f(12_400)):    "12k",
		formatTokenRate(nil):          missingValue,
		sparkline([]float64{0, 1, 8}): " ▁█",
	}
	for got, want := range cases {
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

func TestBuildCollectReport_Throughput(t *testing.T) {
	s := sampleThroughput()
	report := BuildCollectReport(CollectReportInput{Throughput: &s, Filter: CollectFilterOpenPanes, NowMs: tpNow})
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	keys := func(v any) string {
		m := v.(map[string]any)
		out := make([]string, 0, len(m))
		for k := range m {
			out = append(out, k)
		}
		sort.Strings(out)
		return strings.Join(out, ",")
	}
	tp := doc["throughput"].(map[string]any)
	first := tp["providers"].([]any)[0].(map[string]any)
	pinned := map[string]string{
		"throughput": "active,bucketMinutes,providers,requests,requestsText,tag,windowMinutes",
		"provider": "active,buckets,inputTokens,inputTokensPerSec,models,outputTokens,outputTokensPerSec,provider," +
			"requests,responseMs,sparkline,text,ttftMs",
		"model": "inputTokens,inputTokensPerSec,model,outputTokens,outputTokensPerSec,requests,responseMs,text,ttftMs",
		"text":  "inputRate,inputTokens,outputRate,outputTokens,requests,response,ttft",
	}
	got := map[string]string{
		"throughput": keys(tp),
		"provider":   keys(first),
		"model":      keys(first["models"].([]any)[0]),
		"text":       keys(first["text"]),
	}
	for name, want := range pinned {
		if got[name] != want {
			t.Errorf("%s keys = %s, want %s", name, got[name], want)
		}
	}
	text := first["text"].(map[string]any)
	if first["provider"] != "anthropic" || first["active"] != 1.0 || text["requests"] != "2 reqs" ||
		tp["requestsText"] != "4 reqs" || tp["tag"] != "1h" {
		t.Fatalf("throughput = %v", tp)
	}

	empty, _ := json.Marshal(BuildCollectReport(CollectReportInput{NowMs: tpNow}))
	if !strings.Contains(string(empty), `"throughput":null`) {
		t.Fatalf("no throughput must encode as null: %s", empty)
	}
}
