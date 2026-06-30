package rerank

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/adverax/codeatlas/internal/retrieval/search"
)

func sampleHits() []search.ChunkHit {
	return []search.ChunkHit{
		{ChunkID: "0", FilePath: "a.go", Content: "alpha", Score: 0.9},
		{ChunkID: "1", FilePath: "b.go", Content: "bravo", Score: 0.6},
		{ChunkID: "2", FilePath: "c.go", Content: "charlie", Score: 0.3},
	}
}

func TestRESTReranker_ReordersByRelevance(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req rerankRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if len(req.Documents) != 3 {
			t.Errorf("documents = %d, want 3", len(req.Documents))
		}
		// Rank index 2 highest, then 0, then 1 (out of score order on purpose).
		_ = json.NewEncoder(w).Encode(rerankResponse{Results: []struct {
			Index          int     `json:"index"`
			RelevanceScore float64 `json:"relevance_score"`
		}{
			{Index: 1, RelevanceScore: 0.10},
			{Index: 2, RelevanceScore: 0.95},
			{Index: 0, RelevanceScore: 0.50},
		}})
	}))
	defer srv.Close()

	rr, err := NewRESTReranker(RESTOptions{Endpoint: srv.URL, Model: "rerank-test"})
	if err != nil {
		t.Fatalf("NewRESTReranker: %v", err)
	}
	got, err := rr.Rerank(context.Background(), Request{Question: "q", Candidates: sampleHits()})
	if err != nil {
		t.Fatalf("Rerank: %v", err)
	}
	want := []string{"2", "0", "1"}
	if !equal(ids(got), want) {
		t.Fatalf("reranked order = %v, want %v", ids(got), want)
	}
}

func TestRESTReranker_PartialResultsAppendsMissing(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// Only score index 2; 0 and 1 must be appended in original order.
		_ = json.NewEncoder(w).Encode(rerankResponse{Results: []struct {
			Index          int     `json:"index"`
			RelevanceScore float64 `json:"relevance_score"`
		}{{Index: 2, RelevanceScore: 0.99}}})
	}))
	defer srv.Close()

	rr, _ := NewRESTReranker(RESTOptions{Endpoint: srv.URL, Model: "m"})
	got, err := rr.Rerank(context.Background(), Request{Question: "q", Candidates: sampleHits()})
	if err != nil {
		t.Fatalf("Rerank: %v", err)
	}
	if want := []string{"2", "0", "1"}; !equal(ids(got), want) {
		t.Fatalf("partial-results order = %v, want %v", ids(got), want)
	}
}

func TestRESTReranker_RetriesTransientThenSucceeds(t *testing.T) {
	t.Parallel()

	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(rerankResponse{Results: []struct {
			Index          int     `json:"index"`
			RelevanceScore float64 `json:"relevance_score"`
		}{{Index: 0, RelevanceScore: 1}}})
	}))
	defer srv.Close()

	rr, _ := NewRESTReranker(RESTOptions{Endpoint: srv.URL, Model: "m", MaxRetries: 2, Backoff: time.Millisecond})
	if _, err := rr.Rerank(context.Background(), Request{Question: "q", Candidates: sampleHits()}); err != nil {
		t.Fatalf("Rerank after transient retry: %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Fatalf("calls = %d, want 2 (one 503 then success)", got)
	}
}

func TestRESTReranker_FailsFastOn4xx(t *testing.T) {
	t.Parallel()

	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()

	rr, _ := NewRESTReranker(RESTOptions{Endpoint: srv.URL, Model: "m", MaxRetries: 3, Backoff: time.Millisecond})
	if _, err := rr.Rerank(context.Background(), Request{Question: "q", Candidates: sampleHits()}); err == nil {
		t.Fatal("Rerank: expected error on 4xx")
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("calls = %d, want 1 (4xx must not retry)", got)
	}
}

func TestRESTReranker_ExhaustsRetriesReturnsUnavailable(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()

	rr, _ := NewRESTReranker(RESTOptions{Endpoint: srv.URL, Model: "m", MaxRetries: 1, Backoff: time.Millisecond})
	_, err := rr.Rerank(context.Background(), Request{Question: "q", Candidates: sampleHits()})
	if err == nil {
		t.Fatal("Rerank: expected error after exhausting retries")
	}
	if _, ok := err.(*UnavailableError); !ok {
		t.Fatalf("error type = %T, want *UnavailableError", err)
	}
}

func TestNewRESTReranker_RequiresEndpointAndModel(t *testing.T) {
	t.Parallel()
	if _, err := NewRESTReranker(RESTOptions{Model: "m"}); err == nil {
		t.Error("expected error for missing endpoint")
	}
	if _, err := NewRESTReranker(RESTOptions{Endpoint: "http://x"}); err == nil {
		t.Error("expected error for missing model")
	}
}
