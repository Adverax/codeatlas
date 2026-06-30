package generation

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func okBody() string {
	return `{"choices":[{"message":{"content":"{\"facts\":[]}"}}],"usage":{"prompt_tokens":12,"completion_tokens":3}}`
}

// TestREST_RetriesTransientThenSucceeds: two 503s then a 200 succeed within the
// retry budget; the parsed usage is returned.
func TestREST_RetriesTransientThenSucceeds(t *testing.T) {
	var n int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if atomic.AddInt32(&n, 1) <= 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("overloaded"))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(okBody()))
	}))
	defer srv.Close()

	p, err := NewRESTProvider(RESTOptions{Endpoint: srv.URL, Model: "m", MaxRetries: 3, Backoff: time.Millisecond})
	if err != nil {
		t.Fatalf("NewRESTProvider: %v", err)
	}
	resp, err := p.Complete(context.Background(), CompletionRequest{Messages: []Message{{Role: RoleUser, Content: "hi"}}})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if resp.PromptTokens != 12 || resp.CompletionTokens != 3 {
		t.Fatalf("usage not parsed: %+v", resp)
	}
	if atomic.LoadInt32(&n) != 3 {
		t.Fatalf("want 3 attempts, got %d", n)
	}
}

// TestREST_ExhaustsRetriesReturnsUnavailable: persistent 5xx yields a typed
// UnavailableError after exhausting attempts.
func TestREST_ExhaustsRetriesReturnsUnavailable(t *testing.T) {
	var n int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&n, 1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()

	p, _ := NewRESTProvider(RESTOptions{Endpoint: srv.URL, Model: "m", MaxRetries: 2, Backoff: time.Millisecond})
	_, err := p.Complete(context.Background(), CompletionRequest{})
	var ue *UnavailableError
	if !errors.As(err, &ue) {
		t.Fatalf("want *UnavailableError, got %v", err)
	}
	if atomic.LoadInt32(&n) != 3 {
		t.Fatalf("want 3 attempts (1 + 2 retries), got %d", n)
	}
}

// TestREST_FourxxFailsFast: a 400 is non-transient and is not retried.
func TestREST_FourxxFailsFast(t *testing.T) {
	var n int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&n, 1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()

	p, _ := NewRESTProvider(RESTOptions{Endpoint: srv.URL, Model: "m", MaxRetries: 3, Backoff: time.Millisecond})
	_, err := p.Complete(context.Background(), CompletionRequest{})
	if err == nil {
		t.Fatalf("expected error for 400")
	}
	var ue *UnavailableError
	if errors.As(err, &ue) {
		t.Fatalf("400 must not be a transient UnavailableError")
	}
	if atomic.LoadInt32(&n) != 1 {
		t.Fatalf("400 must fail fast (1 attempt), got %d", n)
	}
}

// TestREST_TimeoutHonoursContext: a slow server is aborted by the request context
// and surfaces as transient.
func TestREST_TimeoutHonoursContext(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(200 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(okBody()))
	}))
	defer srv.Close()

	p, _ := NewRESTProvider(RESTOptions{Endpoint: srv.URL, Model: "m", MaxRetries: 0, Backoff: time.Millisecond})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := p.Complete(ctx, CompletionRequest{})
	if err == nil {
		t.Fatalf("expected a timeout error")
	}
}

// TestREST_OverallBudgetBoundsRetries covers NFR-002: when the caller sets an
// overall deadline on ctx (as the generator does), the retry loop divides the
// remaining budget across attempts and the TOTAL wall-clock across all retries
// stays within the budget — it does not run maxRetries x callTimeout.
func TestREST_OverallBudgetBoundsRetries(t *testing.T) {
	// Every attempt is slow (server sleeps) and returns a retryable 503, so without
	// a budget the provider would burn callTimeout per attempt across many retries.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(500 * time.Millisecond):
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	// callTimeout (Timeout) is the full budget; only the overall ctx deadline keeps
	// the total bounded. MaxRetries is high to prove the loop stops on the deadline.
	p, _ := NewRESTProvider(RESTOptions{Endpoint: srv.URL, Model: "m", Timeout: time.Second, MaxRetries: 8, Backoff: time.Millisecond})

	const budget = 200 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()

	start := time.Now()
	_, err := p.Complete(ctx, CompletionRequest{})
	elapsed := time.Since(start)

	var ue *UnavailableError
	if !errors.As(err, &ue) {
		t.Fatalf("want *UnavailableError after exhausting the budget, got %v", err)
	}
	// Total must stay within the budget plus a small scheduling margin — NOT
	// maxRetries x callTimeout (which would be ~9s).
	if elapsed > budget+300*time.Millisecond {
		t.Fatalf("total wall-clock %s exceeded the NFR-002 budget %s", elapsed, budget)
	}
}

// TestREST_HealthySlowAttemptSucceeds covers NFR-002/AC-016: a healthy provider
// whose single response takes LONGER than budget/attempts but well under both the
// per-call timeout and the overall budget MUST succeed. The per-attempt cap is now
// min(callTimeout, remaining) — not remaining/attemptsLeft — so a normal slow-but-
// valid completion is not truncated into a spurious 503.
func TestREST_HealthySlowAttemptSucceeds(t *testing.T) {
	const responseDelay = 150 * time.Millisecond
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(responseDelay):
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(okBody()))
	}))
	defer srv.Close()

	// 3 attempts (MaxRetries 2): budget/attempts ~= 117ms < responseDelay, but both
	// callTimeout (1s) and the overall budget (350ms) comfortably exceed responseDelay.
	// The OLD remaining/attemptsLeft cap would abort attempt 0 at ~117ms -> spurious 503.
	p, _ := NewRESTProvider(RESTOptions{Endpoint: srv.URL, Model: "m", Timeout: time.Second, MaxRetries: 2, Backoff: time.Millisecond})

	ctx, cancel := context.WithTimeout(context.Background(), 350*time.Millisecond)
	defer cancel()

	resp, err := p.Complete(ctx, CompletionRequest{Messages: []Message{{Role: RoleUser, Content: "hi"}}})
	if err != nil {
		t.Fatalf("healthy slow call within budget must succeed, got %v", err)
	}
	if resp.PromptTokens != 12 || resp.CompletionTokens != 3 {
		t.Fatalf("usage not parsed: %+v", resp)
	}
}

// TestREST_SendsModelAndBearer: the adapter sends the model and auth header.
func TestREST_SendsModelAndBearer(t *testing.T) {
	var gotAuth, gotCT string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotCT = r.Header.Get("Content-Type")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(okBody()))
	}))
	defer srv.Close()

	p, _ := NewRESTProvider(RESTOptions{Endpoint: srv.URL, Model: "m", APIKey: "secret-key"})
	if _, err := p.Complete(context.Background(), CompletionRequest{}); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if gotAuth != "Bearer secret-key" {
		t.Fatalf("auth header = %q", gotAuth)
	}
	if gotCT != "application/json" {
		t.Fatalf("content-type = %q", gotCT)
	}
}
