package server

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/adverax/codeatlas/internal/observability/metrics"
	"github.com/adverax/codeatlas/internal/platform/config"
)

// quietLogger discards all log output so test output stays clean.
func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// buildTestHandler wires up the same middleware stack that Run uses and
// registers the supplied mux patterns. It returns the handler and the registry
// so tests can inspect recorded metrics without an HTTP round-trip.
func buildTestHandler(reg *metrics.Registry, mux *http.ServeMux) http.Handler {
	plat := metrics.NewPlatform(reg)
	return recoverMiddleware(quietLogger(), plat, metricsMiddleware(plat, mux))
}

// TestMetricsMiddleware_RouteTemplateLabel asserts that http_requests_total
// carries the matched ServeMux pattern (e.g. "/healthz"), not the raw URL path,
// confirming the unbounded-cardinality fix (NFR-009).
func TestMetricsMiddleware_RouteTemplateLabel(t *testing.T) {
	reg := metrics.NewRegistry()
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	handler := buildTestHandler(reg, mux)

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", rec.Code)
	}

	var b strings.Builder
	reg.WriteText(&b)
	out := b.String()

	// The route label must be the pattern "/healthz", not a raw path.
	want := `http_requests_total{method="GET",path="/healthz",status="200"} 1`
	if !strings.Contains(out, want) {
		t.Errorf("expected route-template label %q in:\n%s", want, out)
	}
}

// TestMetricsMiddleware_UnmatchedRoute asserts that a 404 (no pattern matched)
// is recorded with the label path="unmatched" rather than the raw URL path.
func TestMetricsMiddleware_UnmatchedRoute(t *testing.T) {
	reg := metrics.NewRegistry()
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	handler := buildTestHandler(reg, mux)

	req := httptest.NewRequest(http.MethodGet, "/users/999/settings/deep", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("want 404, got %d", rec.Code)
	}

	var b strings.Builder
	reg.WriteText(&b)
	out := b.String()

	// Must not contain the raw path as a label value.
	if strings.Contains(out, "/users/999/settings/deep") {
		t.Errorf("raw path leaked into metric label:\n%s", out)
	}
	want := `path="unmatched"`
	if !strings.Contains(out, want) {
		t.Errorf("expected %q label for 404 in:\n%s", want, out)
	}
}

// TestRecoverMiddleware_PanicLabelsByRouteTemplate asserts that a panicking
// handler increments panics_recovered_total with the matched route template
// (e.g. "/healthz"), not the raw request URL, even though the panic unwinds
// past metricsMiddleware before ObserveHTTP is called.
func TestRecoverMiddleware_PanicLabelsByRouteTemplate(t *testing.T) {
	reg := metrics.NewRegistry()
	mux := http.NewServeMux()
	// Register a wildcard pattern so {id} is in the matched pattern string.
	mux.HandleFunc("/items/{id}", func(w http.ResponseWriter, _ *http.Request) {
		panic("deliberate test panic")
	})
	plat := metrics.NewPlatform(reg)
	// Full stack: recover wraps metrics wraps mux.
	handler := recoverMiddleware(quietLogger(), plat, metricsMiddleware(plat, mux))

	req := httptest.NewRequest(http.MethodGet, "/items/42", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	// The middleware must recover and return 500.
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("want 500 after panic recovery, got %d", rec.Code)
	}

	var b strings.Builder
	reg.WriteText(&b)
	out := b.String()

	// Panic metric must use the template "/items/{id}", not the raw path "/items/42".
	want := `panics_recovered_total{path="/items/{id}"} 1`
	if !strings.Contains(out, want) {
		t.Errorf("expected route-template panic label %q in:\n%s", want, out)
	}
	if strings.Contains(out, "/items/42") {
		t.Errorf("raw path /items/42 leaked into panic metric label:\n%s", out)
	}
}

// TestBuildRerankerStage_WithEndpoint asserts that a non-empty CODEATLAS_RERANKER_ENDPOINT
// produces a non-nil *rerank.Stage so the query service receives a live reranker.
func TestBuildRerankerStage_WithEndpoint(t *testing.T) {
	cfg := config.RerankerConfig{
		Endpoint:      "http://localhost:9999/rerank",
		Model:         "rerank-test",
		Budget:        2 * time.Second,
		CallTimeout:   2 * time.Second,
		MaxRetries:    1,
		MaxCandidates: 50,
	}
	stage, err := buildRerankerStage(cfg, nil, nil)
	if err != nil {
		t.Fatalf("buildRerankerStage: unexpected error: %v", err)
	}
	if stage == nil {
		t.Fatal("buildRerankerStage: expected non-nil *Stage when endpoint is configured")
	}
}

// TestBuildRerankerStage_WithoutEndpoint asserts that an empty endpoint returns nil so the
// query service uses the raw hybrid order (no typed-nil interface pitfall).
func TestBuildRerankerStage_WithoutEndpoint(t *testing.T) {
	cfg := config.RerankerConfig{} // endpoint is empty
	stage, err := buildRerankerStage(cfg, nil, nil)
	if err != nil {
		t.Fatalf("buildRerankerStage: unexpected error: %v", err)
	}
	if stage != nil {
		t.Fatalf("buildRerankerStage: expected nil when endpoint is empty, got non-nil stage")
	}
}

// TestRecoverMiddleware_Returns500 is a minimal smoke test confirming that any
// panic in a handler results in a 500 response and does not crash the process.
func TestRecoverMiddleware_Returns500(t *testing.T) {
	reg := metrics.NewRegistry()
	mux := http.NewServeMux()
	mux.HandleFunc("/boom", func(_ http.ResponseWriter, _ *http.Request) {
		panic("boom!")
	})
	handler := buildTestHandler(reg, mux)

	req := httptest.NewRequest(http.MethodPost, "/boom", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req) // must not panic

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("want 500, got %d", rec.Code)
	}
}
