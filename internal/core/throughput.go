/**
 * Shared per-response timing facts for the token throughput display.
 *
 * Providers translate whatever their harness records (request markers, first
 * streamed block, completion stamps) into ResponseTiming. A zero timestamp
 * always means "not recorded": shared code never guesses a missing stamp.
 */
package core

// ResponseTiming is one model response as its harness recorded it.
type ResponseTiming struct {
	// ID identifies the response within its harness (message or response
	// id), so two panes resolving one session do not count it twice.
	ID string
	// Provider is the API provider that served the response ("anthropic",
	// "openai", a custom gateway id), when recorded.
	Provider string
	// Model is the model id that served the response, when recorded.
	Model string
	// StartedMs is when the request was sent (unix ms), or 0 when unknown.
	StartedMs int64
	// FirstTokenMs is when the first output token streamed in, or 0 when
	// the harness records no first-output time.
	FirstTokenMs int64
	// CompletedMs is when the response finished, or 0 while it is in flight.
	CompletedMs int64
	// InputTokens is the whole prompt the model read, cached or not.
	InputTokens float64
	// OutputTokens is everything the model generated, reasoning included.
	OutputTokens float64
}

// InFlight reports a request that was sent and has not completed yet.
func (r ResponseTiming) InFlight() bool {
	return r.StartedMs > 0 && r.CompletedMs == 0
}

// TTFTMs is the time from request to first output token, when both stamps
// were recorded in order.
func (r ResponseTiming) TTFTMs() (int64, bool) {
	if r.StartedMs <= 0 || r.FirstTokenMs < r.StartedMs {
		return 0, false
	}
	return r.FirstTokenMs - r.StartedMs, true
}

// DurationMs is the total response time from request to completion.
func (r ResponseTiming) DurationMs() (int64, bool) {
	if r.StartedMs <= 0 || r.CompletedMs < r.StartedMs {
		return 0, false
	}
	return r.CompletedMs - r.StartedMs, true
}

// GenerationMs is how long output took to stream: from the first token when
// it was recorded, otherwise from the request itself. Zero-length spans
// carry no rate and report false.
func (r ResponseTiming) GenerationMs() (int64, bool) {
	from := r.FirstTokenMs
	if _, ok := r.TTFTMs(); !ok {
		from = r.StartedMs
	}
	if from <= 0 || r.CompletedMs <= from {
		return 0, false
	}
	return r.CompletedMs - from, true
}
