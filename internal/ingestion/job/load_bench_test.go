//go:build loadtest

// Load-lane benchmarks for CARD-017 (NFR-001 / AC-077, NFR-008 / AC-084).
//
// These benchmarks are compiled ONLY under -tags=loadtest and exercise the REAL
// parallel pipeline — Orchestrator, intra-job file concurrency, and a shared
// rate-capped embedding path — with a latency-configurable fake embedding
// provider (rateLimitedIndexer) and a synthetic in-memory/temp-dir repo. No
// live GitHub clone or real embedding API is required.
//
// Run in a load environment:
//
//	go test -tags=loadtest -run '^$' \
//	  -bench 'BenchIngestion_100kLOCWithin15Min|BenchIngestion_10ConcurrentProjectsNoContamination' \
//	  -benchtime=1x ./internal/ingestion/job/
//
// How naming works: the AC-anchor names (BenchIngestion_*) are exported plain
// functions taking *testing.B; a BenchmarkBenchIngestion_* wrapper registers
// each one as a Go benchmark. The -bench pattern above matches because
// "BenchIngestion_100kLOCWithin15Min" is a literal substring of the registered
// name "BenchmarkBenchIngestion_100kLOCWithin15Min".
//
// The normal CI lane uses infra-free architectural proxies instead:
//   - ~7.4× throughput proof: TestIntraJob_ParallelMateriallyFasterThanSerial
//   - 10-worker scaleout proof: TestWorkerPool_ClaimsDistinctJobsConcurrently

package job_test

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	ingevents "github.com/adverax/codeatlas/internal/ingestion/events"
	"github.com/adverax/codeatlas/internal/ingestion/job"
)

// --------------------------------------------------------------------------
// Environment-driven configuration (CODEATLAS_LOADTEST_* namespace).
// Defaults are intentionally small so that the quick-verification run
// (-benchtime=1x with no env overrides) finishes in seconds, while real
// load runs set e.g. CODEATLAS_LOADTEST_FILES=1000 CODEATLAS_LOADTEST_LINES=100.
// --------------------------------------------------------------------------

func ltEnvInt(key string, def int) int {
	if s := os.Getenv(key); s != "" {
		if v, err := strconv.Atoi(s); err == nil && v > 0 {
			return v
		}
	}
	return def
}

func ltEnvDuration(key string, def time.Duration) time.Duration {
	if s := os.Getenv(key); s != "" {
		if d, err := time.ParseDuration(s); err == nil && d >= 0 {
			return d
		}
	}
	return def
}

// --------------------------------------------------------------------------
// rateLimitedIndexer — latency-configurable fake Indexer with a global rate cap.
// --------------------------------------------------------------------------

// rateLimitedIndexer is the fake embedding provider for load benchmarks. It
// honours a configurable per-call latency and a global concurrency cap
// (modelling the real token-bucket / concurrency limit in the embedding
// adapter). Every IndexRequest is recorded (without Content, to bound memory)
// so the caller can assert cross-project contamination absence after the run.
type rateLimitedIndexer struct {
	latency time.Duration
	sem     chan struct{} // capacity = rateCap; models max concurrent embed calls

	mu       sync.Mutex
	received []job.IndexRequest
}

func newRateLimitedIndexer(latency time.Duration, rateCap int) *rateLimitedIndexer {
	if rateCap <= 0 {
		rateCap = 1
	}
	return &rateLimitedIndexer{
		latency: latency,
		sem:     make(chan struct{}, rateCap),
	}
}

func (r *rateLimitedIndexer) Index(ctx context.Context, req job.IndexRequest) (job.IndexResult, error) {
	// Acquire a rate-cap slot (models the global embedding concurrency limit).
	select {
	case r.sem <- struct{}{}:
	case <-ctx.Done():
		return job.IndexResult{}, ctx.Err()
	}
	defer func() { <-r.sem }()

	// Simulate per-call embedding latency.
	if r.latency > 0 {
		select {
		case <-time.After(r.latency):
		case <-ctx.Done():
			return job.IndexResult{}, ctx.Err()
		}
	}

	r.mu.Lock()
	// Record only routing fields; Content is omitted to keep memory bounded.
	r.received = append(r.received, job.IndexRequest{
		ProjectID: req.ProjectID,
		JobID:     req.JobID,
		Path:      req.Path,
		Language:  req.Language,
	})
	r.mu.Unlock()

	return job.IndexResult{
		ChunkCount:        1,
		EmbeddingsCreated: 1,
		ContentHash:       "lt-" + req.ProjectID + "/" + req.Path,
	}, nil
}

// pathsForProject returns the set of indexed paths recorded for projectID.
func (r *rateLimitedIndexer) pathsForProject(projectID string) map[string]struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[string]struct{}{}
	for _, req := range r.received {
		if req.ProjectID == projectID {
			out[req.Path] = struct{}{}
		}
	}
	return out
}

// --------------------------------------------------------------------------
// Synthetic repo generator.
// --------------------------------------------------------------------------

// syntheticProjectRepo returns a fakeCloner whose files are rooted under a
// project-scoped subdirectory ("{projID}/file{i}.go") so that cross-project
// contamination is detectable from path prefixes alone. Each file contains at
// least linesPerFile non-blank source lines, satisfying the LOC coverage goal.
func syntheticProjectRepo(projID string, filesCount, linesPerFile int) *fakeCloner {
	pkg := strings.NewReplacer("-", "_", "/", "_").Replace(projID)
	files := make(map[string]string, filesCount)
	for i := 0; i < filesCount; i++ {
		var sb strings.Builder
		fmt.Fprintf(&sb, "package %s\n\n", pkg)
		for l := 0; l < linesPerFile; l++ {
			fmt.Fprintf(&sb, "func %s_f%d_%d() { _ = %d }\n", pkg, i, l, l)
		}
		files[fmt.Sprintf("%s/file%d.go", projID, i)] = sb.String()
	}
	return &fakeCloner{files: files}
}

// --------------------------------------------------------------------------
// runOneJobE — error-returning helper safe for use from goroutines.
// --------------------------------------------------------------------------

type jobRunResult struct {
	elapsed time.Duration
	store   *memStore
	err     error
}

// runOneJobE seeds, orchestrates and returns timing + store for a single
// IngestionJob. It returns an error rather than calling b.Fatalf so it is safe
// to call from goroutines spawned by the benchmark.
func runOneJobE(projID, label string, cloner *fakeCloner, indexer job.Indexer, fileConcurrency int) jobRunResult {
	store := newMemStore()
	id := seedJob(store, label+"-job", projID, label+"-trig")
	orch := job.NewOrchestrator(job.Deps{
		Store:           store,
		Cloner:          cloner,
		Credentials:     staticCreds{},
		Exclusions:      store,
		Connections:     store,
		Indexer:         indexer,
		Snapshots:       store,
		Observer:        nopObserver{},
		FileConcurrency: fileConcurrency,
	})
	start := time.Now()
	err := orch.Run(context.Background(), id)
	return jobRunResult{elapsed: time.Since(start), store: store, err: err}
}

// --------------------------------------------------------------------------
// AC-077 (NFR-001): BenchIngestion_100kLOCWithin15Min
//
// BenchIngestion_100kLOCWithin15Min is the AC-077-anchor function. It asserts
// that a full IngestionJob over a synthetic ~100 000-line source repo completes
// in ≤ 900 s (15 minutes) with intra-job parallelism enabled (NFR-001, AC-077).
//
// The embedding provider and clone source are faked; the real parallel
// chunk→embed→store pipeline and the global rate cap are exercised.
//
// Configurable via environment (defaults sized for fast CI verification):
//
//	CODEATLAS_LOADTEST_FILES     files in the synthetic repo         (default: 10)
//	CODEATLAS_LOADTEST_LINES     non-blank source lines per file     (default: 10)
//	CODEATLAS_LOADTEST_LATENCY   per-embed call latency, e.g. "5ms"  (default: "0s")
//	CODEATLAS_LOADTEST_RATE_CAP  max concurrent embedding calls      (default: 16)
//	CODEATLAS_LOADTEST_WORKERS   intra-job file concurrency          (default: 8)
// --------------------------------------------------------------------------

// BenchIngestion_100kLOCWithin15Min is the AC-077 / NFR-001 anchor function.
// It is invoked by BenchmarkBenchIngestion_100kLOCWithin15Min (the registered Go
// benchmark), which makes it discoverable via:
//
//	go test -tags=loadtest -bench 'BenchIngestion_100kLOCWithin15Min'
func BenchIngestion_100kLOCWithin15Min(b *testing.B) {
	files := ltEnvInt("CODEATLAS_LOADTEST_FILES", 10)
	linesPerFile := ltEnvInt("CODEATLAS_LOADTEST_LINES", 10)
	latency := ltEnvDuration("CODEATLAS_LOADTEST_LATENCY", 0)
	rateCap := ltEnvInt("CODEATLAS_LOADTEST_RATE_CAP", 16)
	workers := ltEnvInt("CODEATLAS_LOADTEST_WORKERS", 8)

	b.Logf("AC-077 config: files=%d linesPerFile=%d latency=%s rateCap=%d fileConcurrency=%d",
		files, linesPerFile, latency, rateCap, workers)

	cloner := syntheticProjectRepo("bench-proj", files, linesPerFile)
	indexer := newRateLimitedIndexer(latency, rateCap)

	const limitNFR001 = 900 * time.Second

	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		res := runOneJobE("bench-proj", fmt.Sprintf("ac077-iter%d", n), cloner, indexer, workers)
		if res.err != nil {
			b.Fatalf("AC-077: Run failed: %v", res.err)
		}
		b.Logf("AC-077 iteration %d: elapsed=%s (limit=%s)", n, res.elapsed, limitNFR001)
		if res.elapsed > limitNFR001 {
			b.Fatalf("AC-077 FAIL (NFR-001): elapsed %s > 900s limit", res.elapsed)
		}

		// Sanity: exactly one terminal state event.
		terminal := len(res.store.eventsOfType(ingevents.TypeIngestionJobCompleted)) +
			len(res.store.eventsOfType(ingevents.TypeIngestionJobPartiallyFailed))
		if terminal != 1 {
			b.Fatalf("AC-077: expected exactly 1 terminal event, got %d", terminal)
		}
	}
}

// BenchmarkBenchIngestion_100kLOCWithin15Min is the registered Go benchmark that
// delegates to BenchIngestion_100kLOCWithin15Min. The registered name contains
// "BenchIngestion_100kLOCWithin15Min" as a literal substring, so:
//
//	go test -tags=loadtest -bench 'BenchIngestion_100kLOCWithin15Min'
//
// matches and runs it.
func BenchmarkBenchIngestion_100kLOCWithin15Min(b *testing.B) {
	BenchIngestion_100kLOCWithin15Min(b)
}

// --------------------------------------------------------------------------
// AC-084 (NFR-008): BenchIngestion_10ConcurrentProjectsNoContamination
//
// BenchIngestion_10ConcurrentProjectsNoContamination asserts that 10 projects'
// IngestionJobs run concurrently via separate Orchestrators, all complete within
// 2× the single-project baseline wall-clock, and no cross-project chunk
// contamination occurs (NFR-008, AC-084).
//
// "No contamination" is proven by verifying that every IndexRequest routed to
// the shared embedding provider carries only that project's own file paths
// (each project's files are path-scoped under "{projID}/"). A request whose
// path prefix does not match the owning project would be a contamination bug.
//
// Uses the same CODEATLAS_LOADTEST_* environment variables as AC-077.
// --------------------------------------------------------------------------

// BenchIngestion_10ConcurrentProjectsNoContamination is the AC-084 / NFR-008
// anchor function. It is invoked by
// BenchmarkBenchIngestion_10ConcurrentProjectsNoContamination.
func BenchIngestion_10ConcurrentProjectsNoContamination(b *testing.B) {
	const nProjects = 10

	files := ltEnvInt("CODEATLAS_LOADTEST_FILES", 10)
	linesPerFile := ltEnvInt("CODEATLAS_LOADTEST_LINES", 10)
	latency := ltEnvDuration("CODEATLAS_LOADTEST_LATENCY", 0)
	rateCap := ltEnvInt("CODEATLAS_LOADTEST_RATE_CAP", 16)
	workers := ltEnvInt("CODEATLAS_LOADTEST_WORKERS", 8)

	b.Logf("AC-084 config: projects=%d files=%d linesPerFile=%d latency=%s rateCap=%d fileConcurrency=%d",
		nProjects, files, linesPerFile, latency, rateCap, workers)

	b.ResetTimer()
	for iter := 0; iter < b.N; iter++ {

		// ---- 1. Single-project baseline (measures the 2× denominator) ----
		singleProjID := fmt.Sprintf("single-iter%d", iter)
		singleCloner := syntheticProjectRepo(singleProjID, files, linesPerFile)
		singleIndexer := newRateLimitedIndexer(latency, rateCap)
		baselineRes := runOneJobE(singleProjID, fmt.Sprintf("baseline-iter%d", iter), singleCloner, singleIndexer, workers)
		if baselineRes.err != nil {
			b.Fatalf("AC-084: baseline Run failed: %v", baselineRes.err)
		}
		singleElapsed := baselineRes.elapsed
		b.Logf("AC-084 iter %d: single-project baseline=%s", iter, singleElapsed)

		// ---- 2. 10-way concurrent run via separate Orchestrators ----
		// A single shared rateLimitedIndexer models the global embedding rate cap
		// across all concurrent projects, exactly as a real deployment would share
		// the embedding provider.
		sharedIndexer := newRateLimitedIndexer(latency, rateCap)

		type projOutcome struct {
			projID  string
			elapsed time.Duration
			store   *memStore
			err     error
		}
		outcomes := make([]projOutcome, nProjects)

		var wg sync.WaitGroup
		concStart := time.Now()
		for i := 0; i < nProjects; i++ {
			i := i
			projID := fmt.Sprintf("proj-%d-iter%d", i, iter)
			cloner := syntheticProjectRepo(projID, files, linesPerFile)
			wg.Add(1)
			go func() {
				defer wg.Done()
				res := runOneJobE(projID, fmt.Sprintf("conc-proj%d-iter%d", i, iter), cloner, sharedIndexer, workers)
				outcomes[i] = projOutcome{
					projID:  projID,
					elapsed: res.elapsed,
					store:   res.store,
					err:     res.err,
				}
			}()
		}
		wg.Wait()
		concWall := time.Since(concStart)

		// Collect goroutine errors (b.Fatalf cannot be called from goroutines).
		for _, o := range outcomes {
			if o.err != nil {
				b.Fatalf("AC-084: project %s Run failed: %v", o.projID, o.err)
			}
		}

		// ---- 3. Time assertion: concurrent wall-clock ≤ 2× single-project time ----
		// A floor of 100 ms prevents false failures from OS-scheduling jitter when
		// both singleElapsed and concWall are in the sub-millisecond range (which
		// can happen with 0 ms latency and small file counts during CI verification).
		twoXLimit := 2 * singleElapsed
		const floorLimit = 100 * time.Millisecond
		if twoXLimit < floorLimit {
			twoXLimit = floorLimit
		}
		b.Logf("AC-084 iter %d: concurrent wall=%s single=%s 2×limit=%s",
			iter, concWall, singleElapsed, twoXLimit)
		if concWall > twoXLimit {
			b.Fatalf("AC-084 FAIL (NFR-008): 10-project concurrent wall=%s > 2×single=%s",
				concWall, twoXLimit)
		}

		// ---- 4. Contamination assertion ----
		// Each project's files are rooted at "{projID}/", so any indexed path that
		// does NOT start with the owning project's prefix is a cross-project leak.
		projIDs := make([]string, nProjects)
		for i, o := range outcomes {
			projIDs[i] = o.projID
		}
		for _, o := range outcomes {
			indexed := sharedIndexer.pathsForProject(o.projID)
			for path := range indexed {
				// Own-prefix check.
				if !strings.HasPrefix(path, o.projID+"/") {
					b.Errorf("AC-084 contamination: project %q indexed path %q (wrong prefix)",
						o.projID, path)
				}
				// Foreign-prefix check: must not carry any sibling project's path prefix.
				for _, other := range projIDs {
					if other != o.projID && strings.HasPrefix(path, other+"/") {
						b.Errorf("AC-084 contamination: project %q has path %q (belongs to %q)",
							o.projID, path, other)
					}
				}
			}

			// Each job must have reached exactly one terminal state event.
			terminal := len(o.store.eventsOfType(ingevents.TypeIngestionJobCompleted)) +
				len(o.store.eventsOfType(ingevents.TypeIngestionJobPartiallyFailed))
			if terminal != 1 {
				b.Errorf("AC-084: project %s: expected 1 terminal event, got %d", o.projID, terminal)
			}
		}

		if b.Failed() {
			b.FailNow()
		}
	}
}

// BenchmarkBenchIngestion_10ConcurrentProjectsNoContamination is the registered
// Go benchmark that delegates to
// BenchIngestion_10ConcurrentProjectsNoContamination. The registered name
// contains "BenchIngestion_10ConcurrentProjectsNoContamination" as a literal
// substring, so:
//
//	go test -tags=loadtest -bench 'BenchIngestion_10ConcurrentProjectsNoContamination'
//
// matches and runs it.
func BenchmarkBenchIngestion_10ConcurrentProjectsNoContamination(b *testing.B) {
	BenchIngestion_10ConcurrentProjectsNoContamination(b)
}
