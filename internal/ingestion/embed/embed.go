// Package embed implements the Embedding Generator / Anti-Corruption Layer
// (COMP-013) over the external embedding-model API (EXT-003) of the CTX-002
// Ingestion bounded context.
//
// It exposes a Provider port (the EXT-003 seam, satisfied by the REST adapter and
// by fakes in tests) and a Generator that turns a list of chunk texts into one
// embedding each, applying the ADR-0005 reuse rule: before calling EXT-003 for a
// chunk it looks the chunk's content_hash up in the chunk store; an existing
// embedding is reused with no API call (FR-017, NFR-006). Calls to the provider
// are batched, run under a concurrency cap, time-bounded, and retried with
// exponential backoff + jitter on transient failures (resilience; ADR-0005
// parallel chunk-hash lookups under ADR-0015 scaling).
package embed

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"
)

// Provider is the EXT-003 embedding-model port. Embed returns one vector per input
// text, in the same order; a non-nil error means the whole batch failed (the
// Generator decides whether to retry).
type Provider interface {
	Embed(ctx context.Context, texts []string) ([][]float32, error)
}

// Lookup is the reuse port (satisfied by the chunk store): given a project and a
// chunk content_hash, it returns the previously stored embedding when one exists
// in the project (ADR-0005, INV-007). A miss returns found=false with a nil error.
type Lookup interface {
	FindEmbedding(ctx context.Context, projectID, contentHash string) (vec []float32, found bool, err error)
}

// Item is one chunk's embedding input: its content_hash (the reuse key) and the
// text to embed.
type Item struct {
	ContentHash string
	Text        string
}

// Result is the outcome of embedding a list of Items. Vectors is aligned with the
// input order; Reused[i] reports whether Vectors[i] came from the store rather
// than a fresh EXT-003 call. Created/ReusedN are the per-job tallies.
type Result struct {
	Vectors [][]float32
	Reused  []bool
	Created int
	ReusedN int
}

// Options tunes batching, concurrency, timeouts and retries. The zero Options is
// valid and uses the defaults.
type Options struct {
	// BatchSize bounds how many texts are sent to the provider per call.
	BatchSize int
	// Concurrency caps how many provider batches run at once.
	Concurrency int
	// CallTimeout bounds a single provider call.
	CallTimeout time.Duration
	// MaxRetries is the number of additional attempts after the first failure.
	MaxRetries int
	// BaseBackoff is the first retry delay; it doubles each attempt with jitter.
	BaseBackoff time.Duration
	// Limiter, when non-nil, is a GLOBAL ceiling on concurrent provider calls
	// shared across every Generate invocation (i.e. across all files, all jobs, all
	// workers) so the total fan-out to EXT-003 stays under a provider-safe bound
	// regardless of intra-job parallelism (ADR-0015). A nil Limiter is unlimited.
	// It MUST be the same instance for every file/job that should share the budget,
	// so set it once on the single process-wide Generator.
	Limiter CallLimiter
}

func (o Options) normalized() Options {
	if o.BatchSize <= 0 {
		o.BatchSize = 64
	}
	if o.Concurrency <= 0 {
		o.Concurrency = 4
	}
	if o.CallTimeout <= 0 {
		o.CallTimeout = 30 * time.Second
	}
	if o.MaxRetries < 0 {
		o.MaxRetries = 0
	}
	if o.MaxRetries == 0 {
		o.MaxRetries = 3
	}
	if o.BaseBackoff <= 0 {
		o.BaseBackoff = 100 * time.Millisecond
	}
	return o
}

// Generator orchestrates reuse + batched, resilient EXT-003 calls. It is safe for
// concurrent use across files.
type Generator struct {
	provider Provider
	lookup   Lookup
	opts     Options
	// sleep and jitter are injectable so tests run without real delays.
	sleep  func(context.Context, time.Duration)
	jitter func(time.Duration) time.Duration
}

// NewGenerator builds a Generator. lookup may be nil to disable reuse (every chunk
// is embedded fresh).
func NewGenerator(provider Provider, lookup Lookup, opts Options) *Generator {
	g := &Generator{
		provider: provider,
		lookup:   lookup,
		opts:     opts.normalized(),
	}
	g.sleep = func(ctx context.Context, d time.Duration) {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ctx.Done():
		case <-t.C:
		}
	}
	rng := rand.New(rand.NewSource(time.Now().UnixNano()))
	var mu sync.Mutex
	g.jitter = func(d time.Duration) time.Duration {
		mu.Lock()
		defer mu.Unlock()
		if d <= 0 {
			return 0
		}
		return time.Duration(rng.Int63n(int64(d)))
	}
	return g
}

// Generate produces one embedding per Item. It first resolves reuse via the Lookup
// (no EXT-003 call for a hit), then embeds the remaining texts in concurrent,
// retried batches. The returned Vectors are aligned with items.
func (g *Generator) Generate(ctx context.Context, projectID string, items []Item) (Result, error) {
	res := Result{
		Vectors: make([][]float32, len(items)),
		Reused:  make([]bool, len(items)),
	}
	if len(items) == 0 {
		return res, nil
	}

	// Phase 1: reuse lookup. Collect the indices that still need embedding. A
	// content_hash already resolved earlier in this same call is reused too, so a
	// file with repeated content embeds it only once.
	resolved := make(map[string][]float32)
	var missIdx []int
	for i, it := range items {
		if vec, ok := resolved[it.ContentHash]; ok {
			res.Vectors[i] = vec
			res.Reused[i] = true
			res.ReusedN++
			continue
		}
		if g.lookup != nil {
			vec, found, err := g.lookup.FindEmbedding(ctx, projectID, it.ContentHash)
			if err != nil {
				return Result{}, fmt.Errorf("embed: reuse lookup: %w", err)
			}
			if found {
				res.Vectors[i] = vec
				res.Reused[i] = true
				res.ReusedN++
				resolved[it.ContentHash] = vec
				continue
			}
		}
		missIdx = append(missIdx, i)
	}
	if len(missIdx) == 0 {
		return res, nil
	}

	// Phase 2: batch + embed the misses concurrently. Deduplicate by content_hash
	// within the miss set so a repeated new hash is embedded once.
	uniqueOrder := make([]string, 0, len(missIdx))
	uniqueText := make(map[string]string)
	idxByHash := make(map[string][]int)
	for _, i := range missIdx {
		h := items[i].ContentHash
		if _, seen := uniqueText[h]; !seen {
			uniqueText[h] = items[i].Text
			uniqueOrder = append(uniqueOrder, h)
		}
		idxByHash[h] = append(idxByHash[h], i)
	}

	vectors, err := g.embedAll(ctx, uniqueOrder, uniqueText)
	if err != nil {
		return Result{}, err
	}
	for h, vec := range vectors {
		for _, i := range idxByHash[h] {
			res.Vectors[i] = vec
		}
	}
	res.Created = len(uniqueOrder)
	return res, nil
}

// embedAll splits the unique hashes into batches and embeds them concurrently
// under the concurrency cap, returning a hash→vector map.
func (g *Generator) embedAll(ctx context.Context, order []string, texts map[string]string) (map[string][]float32, error) {
	type batch struct{ hashes []string }
	var batches []batch
	for i := 0; i < len(order); i += g.opts.BatchSize {
		end := i + g.opts.BatchSize
		if end > len(order) {
			end = len(order)
		}
		batches = append(batches, batch{hashes: order[i:end]})
	}

	out := make(map[string][]float32, len(order))
	var mu sync.Mutex

	grp, gctx := errgroup.WithContext(ctx)
	grp.SetLimit(g.opts.Concurrency)
	for _, b := range batches {
		b := b
		grp.Go(func() error {
			input := make([]string, len(b.hashes))
			for i, h := range b.hashes {
				input[i] = texts[h]
			}
			vecs, err := g.embedBatchWithRetry(gctx, input)
			if err != nil {
				return err
			}
			if len(vecs) != len(b.hashes) {
				return fmt.Errorf("embed: provider returned %d vectors for %d inputs", len(vecs), len(b.hashes))
			}
			mu.Lock()
			for i, h := range b.hashes {
				if len(vecs[i]) == 0 {
					mu.Unlock()
					return fmt.Errorf("embed: provider returned an empty vector for hash %s", h)
				}
				if len(vecs[i]) != Dim {
					mu.Unlock()
					return &NonRetryableError{Err: fmt.Errorf(
						"embed: embedding model returned dim=%d but the schema requires %d; "+
							"use a %d-dim model (e.g. text-embedding-3-small) or migrate the vector column",
						len(vecs[i]), Dim, Dim,
					)}
				}
				out[h] = vecs[i]
			}
			mu.Unlock()
			return nil
		})
	}
	if err := grp.Wait(); err != nil {
		return nil, err
	}
	return out, nil
}

// embedBatchWithRetry calls the provider for one batch with a per-call timeout and
// bounded exponential backoff + jitter on transient failure. A cancelled context
// aborts immediately (no further retries).
func (g *Generator) embedBatchWithRetry(ctx context.Context, texts []string) ([][]float32, error) {
	var lastErr error
	backoff := g.opts.BaseBackoff
	for attempt := 0; attempt <= g.opts.MaxRetries; attempt++ {
		if attempt > 0 {
			delay := backoff + g.jitter(backoff)
			g.sleep(ctx, delay)
			backoff *= 2
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// embedBatchAttempt acquires/releases the global call budget inside its
		// own function scope so the permit is always returned — panic, error, or
		// success — via defer. Acquisition is NOT held during the backoff above so
		// a retrying batch frees its slot for other batches/files/jobs (ADR-0015).
		vecs, err := g.embedBatchAttempt(ctx, texts)
		if err == nil {
			return vecs, nil
		}
		lastErr = err
		// A non-retryable error short-circuits the retry loop.
		var nr *NonRetryableError
		if errors.As(err, &nr) {
			return nil, err
		}
		if ctx.Err() != nil {
			return nil, fmt.Errorf("embed: context done during retry: %w", ctx.Err())
		}
	}
	return nil, fmt.Errorf("embed: provider failed after %d attempts: %w", g.opts.MaxRetries+1, lastErr)
}

// embedBatchAttempt makes a single provider call. The global call-budget slot (if
// configured) is acquired on entry and released via defer so a panic in Embed
// cannot permanently strand a permit from the process-wide cap (ADR-0015).
func (g *Generator) embedBatchAttempt(ctx context.Context, texts []string) ([][]float32, error) {
	if g.opts.Limiter != nil {
		if err := g.opts.Limiter.Acquire(ctx); err != nil {
			return nil, err
		}
		defer g.opts.Limiter.Release()
	}
	callCtx, cancel := context.WithTimeout(ctx, g.opts.CallTimeout)
	defer cancel()
	return g.provider.Embed(callCtx, texts)
}

// NonRetryableError wraps a provider failure that must not be retried (e.g. a 4xx
// client error such as an invalid request or auth failure).
type NonRetryableError struct{ Err error }

func (e *NonRetryableError) Error() string { return e.Err.Error() }
func (e *NonRetryableError) Unwrap() error { return e.Err }
