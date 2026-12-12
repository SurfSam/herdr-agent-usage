/**
 * Collects response timings for the open agent panes through the provider
 * contract. Providers that record no per-response timing are skipped.
 */
package limits

import (
	"strings"

	"github.com/senna-lang/herdr-agent-usage/internal/provider"
	"github.com/senna-lang/herdr-agent-usage/internal/providers"
)

// CollectThroughput resolves every open pane's recent responses and
// summarizes them. Nil when no pane has throughput data.
func CollectThroughput(openPanes []OpenPaneSnapshot, nowMs int64) *ThroughputSummary {
	sinceMs := WindowStartMs(nowMs, ThroughputWindowMinutes)
	var reported []PaneResponseTimings
	for _, pane := range openPanes {
		timed, ok := providers.FindProvider(strings.ToLower(pane.Agent)).(provider.ResponseTimingProvider)
		if !ok {
			continue
		}
		if timings := timed.ResolveResponseTimings(paneResolveInput(pane), sinceMs); len(timings) > 0 {
			reported = append(reported, PaneResponseTimings{Pane: pane, Timings: timings})
		}
	}
	return SummarizeThroughput(reported, nowMs)
}
