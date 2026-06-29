package metrics

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func scrape(t *testing.T, r *Registry) string {
	t.Helper()
	var b strings.Builder
	r.WriteText(&b)
	return b.String()
}

func TestRegistry_CounterRegistrationAndIncrement(t *testing.T) {
	r := NewRegistry()
	c := r.NewCounter("widgets_total", "Widgets made.", "color")

	c.Inc("red")
	c.Inc("red")
	c.Add(3, "blue")
	c.Add(-1, "blue") // negative deltas are ignored on a counter

	out := scrape(t, r)
	for _, want := range []string{
		"# TYPE widgets_total counter",
		`widgets_total{color="red"} 2`,
		`widgets_total{color="blue"} 3`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("scrape missing %q\n--- got ---\n%s", want, out)
		}
	}
}

func TestRegistry_CounterLabelArityMismatchIsDropped(t *testing.T) {
	r := NewRegistry()
	c := r.NewCounter("calls_total", "Calls.", "method")

	// Wrong number of label values must not panic and must not record anything.
	c.Inc()              // too few
	c.Inc("get", "1234") // too many
	c.Inc("get")         // correct

	out := scrape(t, r)
	if !strings.Contains(out, `calls_total{method="get"} 1`) {
		t.Errorf("expected single recorded series, got:\n%s", out)
	}
}

func TestRegistry_GaugeSetAndAdd(t *testing.T) {
	r := NewRegistry()
	g := r.NewGauge("queue_depth", "Items queued.")

	g.Set(5)
	g.Add(2)
	g.Add(-3)

	out := scrape(t, r)
	if !strings.Contains(out, "# TYPE queue_depth gauge") {
		t.Errorf("missing gauge type line:\n%s", out)
	}
	if !strings.Contains(out, "queue_depth 4") {
		t.Errorf("expected gauge value 4, got:\n%s", out)
	}
}

func TestRegistry_HistogramObserve(t *testing.T) {
	r := NewRegistry()
	h := r.NewHistogram("latency_seconds", "Latency.", []float64{0.1, 0.5, 1}, "op")

	h.Observe(0.05, "read") // <= 0.1, 0.5, 1
	h.Observe(0.3, "read")  // <= 0.5, 1
	h.Observe(2, "read")    // only +Inf

	out := scrape(t, r)
	for _, want := range []string{
		"# TYPE latency_seconds histogram",
		`latency_seconds_bucket{op="read",le="0.1"} 1`,
		`latency_seconds_bucket{op="read",le="0.5"} 2`,
		`latency_seconds_bucket{op="read",le="1"} 2`,
		`latency_seconds_bucket{op="read",le="+Inf"} 3`,
		`latency_seconds_count{op="read"} 3`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("scrape missing %q\n--- got ---\n%s", want, out)
		}
	}
	if !strings.Contains(out, `latency_seconds_sum{op="read"} 2.35`) {
		t.Errorf("expected sum 2.35 in:\n%s", out)
	}
}

func TestRegistry_DefaultBucketsWhenEmpty(t *testing.T) {
	r := NewRegistry()
	h := r.NewHistogram("d_seconds", "", nil)
	h.Observe(0.2)
	out := scrape(t, r)
	if !strings.Contains(out, `d_seconds_bucket{le="0.25"}`) {
		t.Errorf("default buckets not applied:\n%s", out)
	}
}

func TestHandler_ServesRegisteredMetrics(t *testing.T) {
	r := NewRegistry()
	r.NewCounter("hits_total", "Hits.").Inc()

	srv := httptest.NewServer(r.Handler())
	defer srv.Close()

	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("Content-Type = %q, want text/plain...", ct)
	}
	var b strings.Builder
	buf := make([]byte, 4096)
	for {
		n, err := resp.Body.Read(buf)
		b.Write(buf[:n])
		if err != nil {
			break
		}
	}
	if !strings.Contains(b.String(), "hits_total 1") {
		t.Errorf("served body missing metric:\n%s", b.String())
	}
}

func TestRegistry_ConcurrentEmissionIsRaceFree(t *testing.T) {
	r := NewRegistry()
	c := r.NewCounter("events_total", "Events.", "kind")
	h := r.NewHistogram("dur_seconds", "Dur.", []float64{1, 2, 3}, "kind")

	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				c.Inc("a")
				h.Observe(1.5, "a")
			}
		}()
	}
	wg.Wait()

	out := scrape(t, r)
	if !strings.Contains(out, `events_total{kind="a"} 5000`) {
		t.Errorf("expected 5000 counter increments, got:\n%s", out)
	}
}
