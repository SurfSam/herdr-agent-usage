/**
 * Renders the throughput block of the Agent Usage pane at the panel's three
 * detail tiers, so it degrades with the subscription and spend blocks. The
 * block opens with a totals header, then one section per API provider:
 *
 *   rich      : provider header, stat tiles, tokens-over-time sparkline,
 *               per-model table when the provider served several models
 *   rich-slim : provider header, stat tiles, sparkline
 *   compact   : one line per provider
 */
package limits

import (
	"fmt"
	"math"
	"strings"
	"unicode/utf8"

	"github.com/senna-lang/herdr-agent-usage/internal/bar"
)

// throughputModelRows caps a provider's model table; the rest fold into "+N".
const throughputModelRows = 4

// missingValue stands in for a figure no response recorded.
const missingValue = "—"

// sparkLevels are the sparkline glyphs, lowest first. An empty bucket is a
// blank so quiet stretches read as gaps rather than as tiny bars.
var sparkLevels = []rune("▁▂▃▄▅▆▇█")

// formatLatency renders a duration: 850ms, 1.2s, 14s, 2m05s.
func formatLatency(ms *float64) string {
	if ms == nil {
		return missingValue
	}
	v := math.Max(0, *ms)
	switch {
	case v < 1000:
		return fmt.Sprintf("%.0fms", v)
	case v < 10_000:
		return fmt.Sprintf("%.1fs", v/1000)
	case v < 60_000:
		return fmt.Sprintf("%.0fs", v/1000)
	default:
		secs := int(math.Round(v / 1000))
		return fmt.Sprintf("%dm%02ds", secs/60, secs%60)
	}
}

// formatTokenRate renders tokens per second without the unit: 8.4, 446, 12k.
func formatTokenRate(rate *float64) string {
	if rate == nil {
		return missingValue
	}
	if *rate < 10 {
		return fmt.Sprintf("%.1f", *rate)
	}
	if *rate < 1000 {
		return fmt.Sprintf("%.0f", *rate)
	}
	return formatCompactTokens(*rate)
}

// throughputTag names the window: "1h", or minutes below an hour.
func throughputTag(minutes int) string {
	if minutes%60 == 0 {
		return fmt.Sprintf("%dh", minutes/60)
	}
	return fmt.Sprintf("%dm", minutes)
}

// sparkline draws one glyph per bucket, scaled to the busiest bucket.
func sparkline(buckets []float64) string {
	peak := 0.0
	for _, b := range buckets {
		peak = math.Max(peak, b)
	}
	var sb strings.Builder
	for _, b := range buckets {
		if b <= 0 || peak <= 0 {
			sb.WriteRune(' ')
			continue
		}
		level := int(math.Ceil(b/peak*float64(len(sparkLevels)))) - 1
		sb.WriteRune(sparkLevels[min(max(level, 0), len(sparkLevels)-1)])
	}
	return sb.String()
}

// activeText is "● 2 active" (green while anything runs) or a dim "idle".
func activeText(active int, layout PanelLayout) string {
	if active == 0 {
		return bar.Dim("idle", layout.Color)
	}
	return bar.Colorize(fmt.Sprintf("● %d active", active), bar.ToneHigh, layout.Color)
}

func requestsText(n int) string {
	if n == 1 {
		return "1 req"
	}
	return fmt.Sprintf("%d reqs", n)
}

// fittedHeader renders title, then the first meta variant that fits the pane
// next to the trailing active text, shedding detail as the pane narrows.
func fittedHeader(title string, metas []string, active int, layout PanelLayout) string {
	suffix := "   " + activeText(active, layout)
	for _, meta := range metas {
		line := title + bar.Dim(meta, layout.Color) + suffix
		if plainWidth(line) <= layout.Columns-1 {
			return line
		}
	}
	return title + suffix
}

// throughputHeader renders "Throughput · 1h · 14 reqs   ● 2 active", shedding
// the request count and then the window tag when the pane is narrow.
func throughputHeader(s ThroughputSummary, layout PanelLayout) string {
	tag := " · " + throughputTag(s.WindowMinutes)
	return fittedHeader(bar.Bold("Throughput", layout.Color), []string{tag + " · " + requestsText(s.Requests), tag}, s.Active, layout)
}

// throughputProviderHeader renders "sipgate · sipgate-coding-plus · 9 reqs   ● 1 active";
// the model is named only when the provider served just one (several get a
// table instead).
func throughputProviderHeader(p ThroughputProvider, layout PanelLayout) string {
	reqs := " · " + requestsText(p.Requests)
	metas := []string{reqs}
	if len(p.Models) == 1 {
		metas = []string{" · " + p.Models[0].Model + reqs, reqs}
	}
	return fittedHeader(bar.Bold(p.Provider, layout.Color), metas, p.Active, layout)
}

// throughputTiles renders the four headline figures as a two-line tile row,
// columns sized to the pane: labels dim above, values below. Narrow columns
// switch to short labels so neighbouring labels never run together.
func throughputTiles(s ThroughputStats, layout PanelLayout) []string {
	tiles := []struct{ label, short, value string }{
		{"TTFT", "TTFT", formatLatency(s.TTFTMs)},
		{"out tok/s", "out/s", formatTokenRate(s.OutputRate)},
		{"in tok/s", "in/s", formatTokenRate(s.InputRate)},
		{"response", "resp", formatLatency(s.ResponseMs)},
	}
	const wideCol = 12
	col := min(max((layout.Columns-4)/len(tiles), 7), wideCol)
	var labels, values strings.Builder
	for _, t := range tiles {
		label := t.label
		if col < wideCol {
			label = t.short
		}
		labels.WriteString(padEnd(label, col))
		values.WriteString(padEnd(t.value, col))
	}
	return []string{
		"  " + bar.Dim(strings.TrimRight(labels.String(), " "), layout.Color),
		"  " + strings.TrimRight(values.String(), " "),
	}
}

// throughputTokensLine renders "tokens ▁▂▅█▃  24.5k out · 1.2M in", dropping
// the input total when the pane is too narrow for it.
func throughputTokensLine(s ThroughputProvider, layout PanelLayout) string {
	line := "  " + bar.Dim("tokens", layout.Color) + " " + bar.Colorize(sparkline(s.Buckets), bar.ToneHigh, layout.Color) +
		"  " + formatCompactTokens(s.OutputTokens) + " out"
	if tail := bar.Dim(" · "+formatCompactTokens(s.InputTokens)+" in", layout.Color); plainWidth(line+tail) <= layout.Columns-1 {
		line += tail
	}
	return line
}

// throughputColumn is one numeric column of the per-model table.
type throughputColumn struct {
	title string
	value func(ThroughputModel) string
}

// throughputColumns are in display order; throughputColumnPriority says
// which survive a narrow pane (TTFT and speed first, response time last).
var (
	throughputColumns = []throughputColumn{
		{"TTFT", func(m ThroughputModel) string { return formatLatency(m.TTFTMs) }},
		{"tok/s", func(m ThroughputModel) string { return formatTokenRate(m.OutputRate) }},
		{"resp", func(m ThroughputModel) string { return formatLatency(m.ResponseMs) }},
		{"out", func(m ThroughputModel) string { return formatCompactTokens(m.OutputTokens) }},
	}
	throughputColumnPriority = []int{0, 1, 3, 2}
)

// throughputModelTable renders the per-model rows under a dim header: model,
// then as many of TTFT, output rate, response time and output tokens as the
// pane fits next to a readable model name.
func throughputModelTable(models []ThroughputModel, layout PanelLayout) []string {
	if len(models) == 0 {
		return nil
	}
	const numCol, minModelCol, maxModelCol = 7, 8, 28
	// Usable width: pane minus the gutter and the two-space indent.
	usable := layout.Columns - 3
	fit := min(len(throughputColumns), max(usable-minModelCol, 0)/numCol)
	keep := make([]bool, len(throughputColumns))
	for _, i := range throughputColumnPriority[:fit] {
		keep[i] = true
	}
	modelCol := min(usable-fit*numCol, maxModelCol)

	row := func(model string, cell func(throughputColumn) string) string {
		var sb strings.Builder
		sb.WriteString("  " + padEnd(truncateRunes(model, modelCol-1), modelCol))
		for i, col := range throughputColumns {
			if keep[i] {
				sb.WriteString(padStart(cell(col), numCol))
			}
		}
		return sb.String()
	}
	lines := []string{bar.Dim(row("model", func(c throughputColumn) string { return c.title }), layout.Color)}
	shown := models[:min(len(models), throughputModelRows)]
	for _, m := range shown {
		lines = append(lines, row(m.Model, func(c throughputColumn) string { return c.value(m) }))
	}
	if extra := len(models) - len(shown); extra > 0 {
		lines = append(lines, "  "+bar.Dim(fmt.Sprintf("+%d more", extra), layout.Color))
	}
	return lines
}

func throughputRichBlock(s ThroughputSummary, layout PanelLayout, withModels bool) []string {
	lines := []string{throughputHeader(s, layout)}
	for _, p := range s.Providers {
		lines = append(lines, throughputProviderHeader(p, layout))
		if p.Requests == 0 {
			continue
		}
		lines = append(lines, throughputTiles(p.ThroughputStats, layout)...)
		lines = append(lines, throughputTokensLine(p, layout))
		if withModels && len(p.Models) > 1 {
			lines = append(lines, throughputModelTable(p.Models, layout)...)
		}
	}
	return lines
}

// throughputCompactLine is "  anthropic ● 2  1.2s · 446/s · 3.2s · 24.5k",
// dropping trailing figures that do not fit.
func throughputCompactLine(s ThroughputProvider, layout PanelLayout) string {
	line := "  " + bar.Bold(truncateRunes(s.Provider, max(layout.Columns/3, 8)), layout.Color)
	if s.Active > 0 {
		line += " " + bar.Colorize(fmt.Sprintf("● %d", s.Active), bar.ToneHigh, layout.Color)
	}
	if s.Requests == 0 {
		return line
	}
	segments := []string{
		formatLatency(s.TTFTMs),
		formatTokenRate(s.OutputRate) + "/s",
		formatLatency(s.ResponseMs),
		formatCompactTokens(s.OutputTokens),
	}
	width := plainWidth(line) + 1
	for i, seg := range segments {
		sep := " · "
		if i == 0 {
			sep = "  "
		}
		if width+utf8.RuneCountInString(sep+seg) > layout.Columns {
			break
		}
		line += sep + seg
		width += utf8.RuneCountInString(sep + seg)
	}
	return line
}

// throughputCompactBlock is a "Throughput · 1h" title over one line per provider.
func throughputCompactBlock(s ThroughputSummary, layout PanelLayout) []string {
	lines := []string{bar.Bold("Throughput", layout.Color) + bar.Dim(" · "+throughputTag(s.WindowMinutes), layout.Color)}
	for _, p := range s.Providers {
		lines = append(lines, throughputCompactLine(p, layout))
	}
	return lines
}

func throughputBlock(s ThroughputSummary, layout PanelLayout) panelBlock {
	return panelBlock{
		rich:     func() []string { return throughputRichBlock(s, layout, true) },
		richSlim: func() []string { return throughputRichBlock(s, layout, false) },
		compact:  func() []string { return throughputCompactBlock(s, layout) },
	}
}

func truncateRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	runes := []rune(s)
	return string(runes[:n-1]) + "…"
}

func padStart(s string, n int) string {
	if pad := n - utf8.RuneCountInString(s); pad > 0 {
		return strings.Repeat(" ", pad) + s
	}
	return s
}
