/**
 * Live token throughput across the open agent panes.
 *
 * Providers report per-response timing facts (core.ResponseTiming); this file
 * turns them into the dashboard figures: time to first token, output and
 * input token rates, total response time, in-flight requests, and output
 * tokens over time. Everything here is pure; transcript reads live in
 * throughput_io.go behind the provider contract.
 *
 * Aggregation choices:
 *   - TTFT and response time are medians: one stalled request should not
 *     move the headline the way a mean would.
 *   - Token rates are token-weighted (total tokens / total seconds), which is
 *     the actual sustained speed rather than an average of per-request rates
 *     that a 3-token reply could dominate.
 *   - Output rate is measured from the first token where the harness
 *     records it, otherwise from the request itself. Input rate is the
 *     prompt read before the first token, so it only exists where TTFT does.
 */
package limits

import (
	"cmp"
	"slices"
	"strings"

	"github.com/senna-lang/herdr-agent-usage/internal/core"
)

const (
	// ThroughputWindowMinutes is the rolling window the display covers.
	ThroughputWindowMinutes = 60
	// ThroughputBucketMinutes is the width of one "tokens generated" bar.
	ThroughputBucketMinutes = 5
	// throughputStaleInFlightMs bounds how long an in-flight request is
	// believed when the host reports no pane status: a request the harness
	// never closed (killed process, aborted turn) must not stay "active".
	throughputStaleInFlightMs = 10 * 60_000
)

// ThroughputStats are the figures for one set of completed responses.
// Nil pointers mean no response in the set recorded the needed stamps.
type ThroughputStats struct {
	Requests int
	// TTFTMs is the median time to first token.
	TTFTMs *float64
	// OutputRate and InputRate are tokens per second, token-weighted.
	OutputRate *float64
	InputRate  *float64
	// ResponseMs is the median total response time.
	ResponseMs   *float64
	OutputTokens float64
	InputTokens  float64
}

// ThroughputModel is one model's share of the window.
type ThroughputModel struct {
	Model string
	ThroughputStats
}

// ThroughputActive counts in-flight requests for one agent.
type ThroughputActive struct {
	Agent string
	Count int
}

// ThroughputSummary is the panel's throughput block.
type ThroughputSummary struct {
	WindowMinutes int
	BucketMinutes int
	ThroughputStats
	// Active is the number of requests in flight right now.
	Active        int
	ActiveByAgent []ThroughputActive
	// Buckets are output tokens per BucketMinutes slice, oldest first.
	Buckets []float64
	// Models are ordered by output tokens, then request count.
	Models []ThroughputModel
}

// PaneResponseTimings is what one open pane's provider reported.
type PaneResponseTimings struct {
	Pane    OpenPaneSnapshot
	Timings []core.ResponseTiming
}

// unknownModelLabel names responses whose harness recorded no model.
const unknownModelLabel = "unknown"

// SummarizeThroughput aggregates every pane's responses that completed in
// the window ending at nowMs, plus the requests in flight now. Nil when
// there is nothing to show.
func SummarizeThroughput(panes []PaneResponseTimings, nowMs int64) *ThroughputSummary {
	startMs := WindowStartMs(nowMs, ThroughputWindowMinutes)
	completed, active := partitionResponses(panes, startMs, nowMs)
	if len(completed) == 0 && len(active) == 0 {
		return nil
	}

	summary := &ThroughputSummary{
		WindowMinutes:   ThroughputWindowMinutes,
		BucketMinutes:   ThroughputBucketMinutes,
		ThroughputStats: throughputStats(completed),
		Buckets:         outputBuckets(completed, startMs),
		Models:          modelBreakdown(completed),
		ActiveByAgent:   active,
	}
	for _, a := range active {
		summary.Active += a.Count
	}
	return summary
}

// partitionResponses splits the reported responses into those that completed
// inside the window and per-agent in-flight counts. A response reported by
// two panes (both resolved to one session) is counted once.
func partitionResponses(panes []PaneResponseTimings, startMs, nowMs int64) ([]core.ResponseTiming, []ThroughputActive) {
	seen := make(map[string]bool)
	activeByAgent := make(map[string]int)
	var completed []core.ResponseTiming
	for _, pane := range panes {
		agent := strings.ToLower(pane.Pane.Agent)
		for _, r := range pane.Timings {
			if r.ID != "" {
				key := agent + "\x00" + r.ID
				if seen[key] {
					continue
				}
				seen[key] = true
			}
			switch {
			case r.InFlight():
				if inFlightBelieved(pane.Pane.Status, r, nowMs) {
					activeByAgent[agent]++
				}
			case r.CompletedMs >= startMs:
				completed = append(completed, r)
			}
		}
	}

	active := make([]ThroughputActive, 0, len(activeByAgent))
	for agent, count := range activeByAgent {
		active = append(active, ThroughputActive{Agent: agent, Count: count})
	}
	slices.SortFunc(active, func(a, b ThroughputActive) int {
		return cmp.Or(cmp.Compare(b.Count, a.Count), cmp.Compare(a.Agent, b.Agent))
	})
	return completed, active
}

// inFlightBelieved decides whether an unfinished request is really running.
// A host-reported status is authoritative: only a working agent can have a
// request out. Without one, an old unfinished request is presumed abandoned.
func inFlightBelieved(status string, r core.ResponseTiming, nowMs int64) bool {
	if status != "" {
		return status == "working"
	}
	return nowMs-r.StartedMs <= throughputStaleInFlightMs
}

// throughputStats computes the dashboard figures for one response set.
func throughputStats(responses []core.ResponseTiming) ThroughputStats {
	stats := ThroughputStats{Requests: len(responses)}
	var ttfts, durations []int64
	var genMs, genTokens, prefillMs, prefillTokens float64
	for _, r := range responses {
		stats.OutputTokens += r.OutputTokens
		stats.InputTokens += r.InputTokens
		if ttft, ok := r.TTFTMs(); ok {
			ttfts = append(ttfts, ttft)
			// The prompt is read before the first token; a zero TTFT has no rate.
			if ttft > 0 && r.InputTokens > 0 {
				prefillMs += float64(ttft)
				prefillTokens += r.InputTokens
			}
		}
		if d, ok := r.DurationMs(); ok {
			durations = append(durations, d)
		}
		if g, ok := r.GenerationMs(); ok && r.OutputTokens > 0 {
			genMs += float64(g)
			genTokens += r.OutputTokens
		}
	}
	stats.TTFTMs = medianMs(ttfts)
	stats.ResponseMs = medianMs(durations)
	stats.OutputRate = ratePerSecond(genTokens, genMs)
	stats.InputRate = ratePerSecond(prefillTokens, prefillMs)
	return stats
}

func medianMs(values []int64) *float64 {
	if len(values) == 0 {
		return nil
	}
	slices.Sort(values)
	mid := len(values) / 2
	m := float64(values[mid])
	if len(values)%2 == 0 {
		m = (float64(values[mid-1]) + m) / 2
	}
	return &m
}

func ratePerSecond(tokens, ms float64) *float64 {
	if ms <= 0 || tokens <= 0 {
		return nil
	}
	rate := tokens / (ms / 1000)
	return &rate
}

// outputBuckets totals output tokens per bucket by completion time. A
// completion stamped slightly ahead of nowMs (clock skew between the harness
// and this process) lands in the newest bucket rather than vanishing.
func outputBuckets(responses []core.ResponseTiming, startMs int64) []float64 {
	n := ThroughputWindowMinutes / ThroughputBucketMinutes
	bucketMs := int64(ThroughputBucketMinutes) * 60_000
	buckets := make([]float64, n)
	for _, r := range responses {
		i := int((r.CompletedMs - startMs) / bucketMs)
		buckets[min(max(i, 0), n-1)] += r.OutputTokens
	}
	return buckets
}

// modelBreakdown groups responses by model, busiest first.
func modelBreakdown(responses []core.ResponseTiming) []ThroughputModel {
	byModel := make(map[string][]core.ResponseTiming)
	for _, r := range responses {
		model := r.Model
		if model == "" {
			model = unknownModelLabel
		}
		byModel[model] = append(byModel[model], r)
	}
	models := make([]ThroughputModel, 0, len(byModel))
	for model, rs := range byModel {
		models = append(models, ThroughputModel{Model: model, ThroughputStats: throughputStats(rs)})
	}
	slices.SortFunc(models, func(a, b ThroughputModel) int {
		return cmp.Or(
			cmp.Compare(b.OutputTokens, a.OutputTokens),
			cmp.Compare(b.Requests, a.Requests),
			cmp.Compare(a.Model, b.Model),
		)
	})
	return models
}
