package embed

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestHashClient_DeterministicAndUnitNorm verifies the dev embedder is
// deterministic and unit-normalised (matching the ingestion hash embedder's
// contract) so cosine search is well-behaved.
func TestHashClient_DeterministicAndUnitNorm(t *testing.T) {
	c := NewHashClient()
	a, err := c.EmbedQuery(context.Background(), "the payments module")
	if err != nil {
		t.Fatalf("EmbedQuery: %v", err)
	}
	b, _ := c.EmbedQuery(context.Background(), "the payments module")
	if len(a) != Dim {
		t.Fatalf("dim=%d want %d", len(a), Dim)
	}
	for i := range a {
		if a[i] != b[i] {
			t.Fatalf("non-deterministic at %d: %f != %f", i, a[i], b[i])
		}
	}
	var sum float64
	for _, v := range a {
		sum += float64(v) * float64(v)
	}
	if math.Abs(math.Sqrt(sum)-1) > 1e-4 {
		t.Errorf("vector not unit-norm: |v|=%f", math.Sqrt(sum))
	}

	// Different text yields a different vector.
	d, _ := c.EmbedQuery(context.Background(), "the billing module")
	same := true
	for i := range a {
		if a[i] != d[i] {
			same = false
			break
		}
	}
	if same {
		t.Error("distinct texts produced identical vectors")
	}
}

// TestRESTClient_EmbedQuery verifies the REST adapter posts the OpenAI-compatible
// shape and parses the embedding back.
func TestRESTClient_EmbedQuery(t *testing.T) {
	want := make([]float32, Dim)
	for i := range want {
		want[i] = float32(i%7) * 0.01
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer k" {
			t.Errorf("missing bearer auth, got %q", got)
		}
		var req embedRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if len(req.Input) != 1 || req.Input[0] != "hello" {
			t.Errorf("unexpected input %+v", req.Input)
		}
		_ = json.NewEncoder(w).Encode(embedResponse{Data: []struct {
			Embedding []float32 `json:"embedding"`
			Index     int       `json:"index"`
		}{{Embedding: want, Index: 0}}})
	}))
	defer srv.Close()

	c, err := NewRESTClient(RESTOptions{Endpoint: srv.URL, APIKey: "k", Model: "m"})
	if err != nil {
		t.Fatalf("NewRESTClient: %v", err)
	}
	got, err := c.EmbedQuery(context.Background(), "hello")
	if err != nil {
		t.Fatalf("EmbedQuery: %v", err)
	}
	if len(got) != Dim {
		t.Fatalf("dim=%d want %d", len(got), Dim)
	}
}

// TestRESTClient_DimMismatch verifies a wrong-width vector is rejected (it cannot
// be compared against the stored chunk embeddings).
func TestRESTClient_DimMismatch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(embedResponse{Data: []struct {
			Embedding []float32 `json:"embedding"`
			Index     int       `json:"index"`
		}{{Embedding: []float32{1, 2, 3}, Index: 0}}})
	}))
	defer srv.Close()
	c, _ := NewRESTClient(RESTOptions{Endpoint: srv.URL, Model: "m"})
	if _, err := c.EmbedQuery(context.Background(), "x"); err == nil {
		t.Error("expected a dimension-mismatch error")
	}
}

// TestRESTClient_Validation checks construction guards.
func TestRESTClient_Validation(t *testing.T) {
	if _, err := NewRESTClient(RESTOptions{Model: "m"}); err == nil {
		t.Error("expected error for missing endpoint")
	}
	if _, err := NewRESTClient(RESTOptions{Endpoint: "x"}); err == nil {
		t.Error("expected error for missing model")
	}
}
