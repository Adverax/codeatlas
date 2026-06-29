package metrics

import "strconv"

// Platform holds the metric families for the shared foundation emit points
// (NFR-009): HTTP request handling, panic recovery, and outbox-relay event
// delivery. It is constructed once per process and shared by the server and
// worker entrypoints.
//
// Its EventDelivered / EventFailed methods satisfy the
// internal/platform/events.Metrics interface, so a Platform can be attached to
// the relay without the events package importing this one.
type Platform struct {
	httpRequests    *Counter
	httpDuration    *Histogram
	panicsRecovered *Counter
	eventsDelivered *Counter
	eventsFailed    *Counter
}

// NewPlatform registers the foundation metric families on reg.
func NewPlatform(reg *Registry) *Platform {
	return &Platform{
		httpRequests:    reg.NewCounter("http_requests_total", "HTTP requests handled.", "method", "path", "status"),
		httpDuration:    reg.NewHistogram("http_request_duration_seconds", "HTTP request handling latency.", nil, "method", "path"),
		panicsRecovered: reg.NewCounter("panics_recovered_total", "Panics caught by the recovery middleware.", "path"),
		eventsDelivered: reg.NewCounter("relay_events_delivered_total", "Outbox events successfully delivered.", "event_type"),
		eventsFailed:    reg.NewCounter("relay_events_failed_total", "Outbox event delivery failures.", "event_type"),
	}
}

// ObserveHTTP records a completed HTTP request: its count (labelled by status)
// and its duration in seconds.
func (p *Platform) ObserveHTTP(method, path string, status int, seconds float64) {
	p.httpRequests.Inc(method, path, strconv.Itoa(status))
	p.httpDuration.Observe(seconds, method, path)
}

// PanicRecovered increments the panic-recovery counter for the given request path.
func (p *Platform) PanicRecovered(path string) { p.panicsRecovered.Inc(path) }

// EventDelivered satisfies events.Metrics.
func (p *Platform) EventDelivered(eventType string) { p.eventsDelivered.Inc(eventType) }

// EventFailed satisfies events.Metrics.
func (p *Platform) EventFailed(eventType string) { p.eventsFailed.Inc(eventType) }
