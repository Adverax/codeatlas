package worker

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

// TestBuildMetricsServer_ExposesRelayMetrics verifies that relay
// delivered/failed counters appear on the registry that the worker's /metrics
// endpoint actually serves (i.e. not orphaned on a different registry).
func TestBuildMetricsServer_ExposesRelayMetrics(t *testing.T) {
	_, plat, srv, ln, err := buildMetricsServer(":0") // :0 → OS-assigned port
	if err != nil {
		t.Fatalf("buildMetricsServer: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	// Record delivery outcomes via the Platform attached to the registry.
	plat.EventDelivered("project.created")
	plat.EventDelivered("project.created")
	plat.EventFailed("project.created")

	// Serve in the background — listener is already bound so this is safe.
	go func() { _ = srv.Serve(ln) }()

	// Scrape /metrics from the live server.
	resp, err := http.Get("http://" + ln.Addr().String() + "/metrics")
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	body, _ := io.ReadAll(resp.Body)
	out := string(body)

	for _, want := range []string{
		`relay_events_delivered_total{event_type="project.created"} 2`,
		`relay_events_failed_total{event_type="project.created"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("metrics body missing %q\n--- got ---\n%s", want, out)
		}
	}
}

// TestBuildMetricsServer_BindFailureFast verifies that buildMetricsServer
// returns an error immediately when the address is already in use, so Run
// fails fast instead of silently losing metrics (NFR-009).
func TestBuildMetricsServer_BindFailureFast(t *testing.T) {
	// First binding succeeds and holds the port.
	_, _, srv1, ln1, err := buildMetricsServer(":0")
	if err != nil {
		t.Fatalf("first bind failed unexpectedly: %v", err)
	}
	t.Cleanup(func() { _ = srv1.Close() })

	addr := ln1.Addr().String() // e.g. "[::]:54321"

	// Attempting to bind the same port while the first listener is open must fail.
	_, _, _, _, err = buildMetricsServer(addr)
	if err == nil {
		t.Error("expected bind error on duplicate address, got nil")
	}
}

// TestBuildMetricsServer_RegistryNotOrphaned verifies that the Platform
// returned by buildMetricsServer records onto the same Registry that the
// HTTP handler serves — i.e. metrics are not orphaned on a discarded registry.
func TestBuildMetricsServer_RegistryNotOrphaned(t *testing.T) {
	reg, plat, _, _, err := buildMetricsServer(":0")
	if err != nil {
		t.Fatalf("buildMetricsServer: %v", err)
	}

	plat.EventDelivered("x.happened")

	var b strings.Builder
	reg.WriteText(&b)
	out := b.String()

	if !strings.Contains(out, `relay_events_delivered_total{event_type="x.happened"} 1`) {
		t.Errorf("counter not visible on returned registry:\n%s", out)
	}
}
