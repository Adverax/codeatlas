package collector

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/adverax/codeatlas/internal/observability/metrics"
)

// newTestCollector returns a Collector whose logs are captured as JSON lines in
// buf and whose metrics can be scraped from reg.
func newTestCollector(t *testing.T) (*Collector, *metrics.Registry, *bytes.Buffer) {
	t.Helper()
	buf := &bytes.Buffer{}
	logger := slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	reg := metrics.NewRegistry()
	return New(logger, reg), reg, buf
}

func scrapeMetrics(t *testing.T, reg *metrics.Registry) string {
	t.Helper()
	var b strings.Builder
	reg.WriteText(&b)
	return b.String()
}

// TestObservability_IngestionMetricsEmittedOnCompletion covers AC-071.
func TestObservability_IngestionMetricsEmittedOnCompletion(t *testing.T) {
	c, reg, _ := newTestCollector(t)

	c.IngestionJobCompleted(context.Background(), "proj-1", IngestionResult{
		JobID:             "job-1",
		FilesIndexed:      200,
		FilesSkipped:      5,
		FilesFailed:       0,
		ChunksCreated:     1800,
		EmbeddingsCreated: 1700,
		EmbeddingsReused:  100,
		Duration:          3 * time.Second,
	})

	out := scrapeMetrics(t, reg)
	for _, want := range []string{
		`ingestion_files_indexed_total{project_id="proj-1",context="ingestion"} 200`,
		`ingestion_files_skipped_total{project_id="proj-1",context="ingestion"} 5`,
		`ingestion_chunks_created_total{project_id="proj-1",context="ingestion"} 1800`,
		`ingestion_embeddings_created_total{project_id="proj-1",context="ingestion"} 1700`,
		`ingestion_embeddings_reused_total{project_id="proj-1",context="ingestion"} 100`,
		`ingestion_duration_seconds_count{project_id="proj-1",context="ingestion"} 1`,
		`ingestion_jobs_completed_total{project_id="proj-1",context="ingestion"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("ingestion metrics missing %q\n--- got ---\n%s", want, out)
		}
	}
}

// TestObservability_AnswerMetricsEmittedOnGeneration covers AC-072.
func TestObservability_AnswerMetricsEmittedOnGeneration(t *testing.T) {
	c, reg, buf := newTestCollector(t)

	c.AnswerGenerated(context.Background(), "proj-2", AnswerResult{
		QuestionID:       "q-1",
		Model:            "claude-sonnet",
		RetrievalLatency: 120 * time.Millisecond,
		RerankingLatency: 30 * time.Millisecond,
		LLMLatency:       900 * time.Millisecond,
		AnswerLatency:    1100 * time.Millisecond,
		TokenCount:       1500,
		CostUSD:          0.0042,
	})

	out := scrapeMetrics(t, reg)
	// AnswerGenerated owns only llm_latency and answer_latency histograms.
	// retrieval_latency and reranking_latency are owned by RetrievalQuery and
	// Reranking respectively; they must NOT appear here (only AnswerGenerated
	// was called in this test, so those counts should be absent / 0).
	for _, want := range []string{
		`llm_latency_seconds_count{project_id="proj-2",context="retrieval"} 1`,
		`answer_latency_seconds_count{project_id="proj-2",context="retrieval"} 1`,
		`llm_token_count{project_id="proj-2",context="retrieval"} 1500`,
		`llm_cost_usd{project_id="proj-2",context="retrieval"} 0.0042`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("answer metrics missing %q\n--- got ---\n%s", want, out)
		}
	}
	// retrieval_latency and reranking_latency must NOT be incremented by
	// AnswerGenerated alone — if they appear it means the double-observe bug
	// has regressed.
	for _, absent := range []string{
		`retrieval_latency_seconds_count{project_id="proj-2",context="retrieval"}`,
		`reranking_latency_seconds_count{project_id="proj-2",context="retrieval"}`,
	} {
		if strings.Contains(out, absent) {
			t.Errorf("AnswerGenerated must not observe retrieval/reranking latency; found %q\n--- got ---\n%s", absent, out)
		}
	}

	// The structured log must carry token_count, cost_usd, and the model (llm_model).
	rec := lastLog(t, buf)
	if rec["msg"] != "answer_generated" {
		t.Fatalf("last log msg = %v, want answer_generated", rec["msg"])
	}
	if rec["token_count"].(float64) != 1500 {
		t.Errorf("log token_count = %v, want 1500", rec["token_count"])
	}
	if rec["llm_model"] != "claude-sonnet" {
		t.Errorf("log llm_model = %v, want claude-sonnet", rec["llm_model"])
	}
	if _, ok := rec["cost_usd"]; !ok {
		t.Error("log missing cost_usd")
	}
}

// TestObservability_FailedFilesIncrementFailedCount covers AC-073.
func TestObservability_FailedFilesIncrementFailedCount(t *testing.T) {
	c, reg, _ := newTestCollector(t)

	c.IngestionJobPartiallyFailed(context.Background(), "proj-3", IngestionResult{
		JobID:        "job-3",
		FilesIndexed: 190,
		FilesFailed:  10,
		Duration:     2 * time.Second,
	})

	out := scrapeMetrics(t, reg)
	want := `ingestion_files_failed_total{project_id="proj-3",context="ingestion"} 10`
	if !strings.Contains(out, want) {
		t.Errorf("expected failed counter incremented by 10: %q\n--- got ---\n%s", want, out)
	}
}

// TestObservability_JobFailedIncrementsDedicatedCounter (F-005): a hard job
// failure records the dedicated ingestion_jobs_failed_total counter and an
// ingestion_job_failed log — distinct from the per-file FileFailed metric.
func TestObservability_JobFailedIncrementsDedicatedCounter(t *testing.T) {
	c, reg, buf := newTestCollector(t)

	c.IngestionJobFailed(context.Background(), "proj-hf", "job-hf", "clone failed: repository unreachable")

	out := scrapeMetrics(t, reg)
	want := `ingestion_jobs_failed_total{project_id="proj-hf",context="ingestion"} 1`
	if !strings.Contains(out, want) {
		t.Errorf("expected job-failed counter incremented:\n%s", out)
	}
	if !logMessages(t, buf)["ingestion_job_failed"] {
		t.Error("missing ingestion_job_failed structured log entry")
	}
}

// TestObservability_AllPipelineStagesEmitLogs covers AC-085.
func TestObservability_AllPipelineStagesEmitLogs(t *testing.T) {
	c, reg, buf := newTestCollector(t)
	ctx := context.Background()
	const pid = "proj-e2e"

	// Drive one full end-to-end flow: ingest + ask + answer.
	c.IngestionJobStarted(ctx, pid, "job-9")
	c.FileIndexed(ctx, pid, "a.go")
	c.FileSkipped(ctx, pid, "vendor/x.go", "excluded")
	c.FileFailed(ctx, pid, "b.go", "parse error")
	c.IngestionJobCompleted(ctx, pid, IngestionResult{JobID: "job-9", FilesIndexed: 1, FilesSkipped: 1, FilesFailed: 1, Duration: time.Second})
	c.QuestionSubmitted(ctx, pid, "q-9")
	c.RetrievalQuery(ctx, pid, 100*time.Millisecond, 8)
	c.Reranking(ctx, pid, 20*time.Millisecond)
	c.ContextAssembly(ctx, pid, 3200)
	c.LLMCall(ctx, pid, LLMParams{Model: "claude-sonnet", MaxTokens: 1024, Temperature: 0.2, PromptChars: 4000})
	c.AnswerGenerated(ctx, pid, AnswerResult{QuestionID: "q-9", Model: "claude-sonnet", TokenCount: 1200, CostUSD: 0.003, AnswerLatency: time.Second})

	msgs := logMessages(t, buf)
	required := []string{
		"ingestion_job_started",
		"file_indexed",
		"file_skipped",
		"file_failed",
		"ingestion_job_completed",
		"question_submitted",
		"retrieval_query",
		"reranking",
		"context_assembly",
		"llm_call",
		"answer_generated",
	}
	for _, want := range required {
		if !msgs[want] {
			t.Errorf("missing structured log entry for pipeline stage %q", want)
		}
	}

	// AnswerGenerated must carry token_count and cost_usd (NFR-009 / AC-085).
	rec := lastLog(t, buf)
	if _, ok := rec["token_count"]; !ok {
		t.Error("answer_generated log missing token_count")
	}
	if _, ok := rec["cost_usd"]; !ok {
		t.Error("answer_generated log missing cost_usd")
	}

	// AC-085 regression guard: each histogram must be observed exactly once per
	// emit-point owner, not double-counted via AnswerGenerated.
	//
	// Pipeline above: RetrievalQuery x1, Reranking x1, AnswerGenerated x1.
	// retrieval_latency → owned by RetrievalQuery  → count must be 1
	// reranking_latency → owned by Reranking       → count must be 1
	// llm_latency       → owned by AnswerGenerated → count must be 1
	// answer_latency    → owned by AnswerGenerated → count must be 1
	out := scrapeMetrics(t, reg)
	for _, want := range []string{
		`retrieval_latency_seconds_count{project_id="` + pid + `",context="retrieval"} 1`,
		`reranking_latency_seconds_count{project_id="` + pid + `",context="retrieval"} 1`,
		`llm_latency_seconds_count{project_id="` + pid + `",context="retrieval"} 1`,
		`answer_latency_seconds_count{project_id="` + pid + `",context="retrieval"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("AC-085 histogram count wrong (double-observe bug?); missing %q\n--- got ---\n%s", want, out)
		}
	}
}

// logMessages returns the set of "msg" values across all JSON log lines in buf.
func logMessages(t *testing.T, buf *bytes.Buffer) map[string]bool {
	t.Helper()
	out := make(map[string]bool)
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("invalid JSON log line %q: %v", line, err)
		}
		if m, ok := rec["msg"].(string); ok {
			out[m] = true
		}
	}
	return out
}

// lastLog returns the last JSON log record in buf.
func lastLog(t *testing.T, buf *bytes.Buffer) map[string]any {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	var rec map[string]any
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &rec); err != nil {
		t.Fatalf("invalid JSON log line: %v", err)
	}
	return rec
}
