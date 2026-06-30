// Package collector implements the Observability Collector (COMP-030) of the
// CTX-006 Platform Observability context.
//
// It is the shared library every bounded context imports at its event-emit
// points. Each emit method does two things atomically from the caller's point of
// view: it writes a structured log entry (slog) and it records the corresponding
// Prometheus metrics (internal/observability/metrics). Per ADR-0009 this is an
// in-process call with no remote dependency, so it never adds latency or a
// failure mode to the pipeline being observed; per NFR-009 every pipeline stage
// has a dedicated emit method so 100% of pipeline events are observable.
//
// Importing this package from another bounded context is the explicit NFR-007
// carve-out documented in ADR-0009 and enforced by
// internal/observability/conformance.
package collector

import (
	"context"
	"log/slog"
	"time"

	"github.com/adverax/codeatlas/internal/observability/metrics"
)

// Context label values identify the producing bounded context on every metric
// and log entry (ADR-0009: all metrics labelled with project_id and context).
const (
	ctxIngestion = "ingestion"
	ctxRetrieval = "retrieval"
)

// labelNames is the fixed label set applied to every pipeline metric.
var labelNames = []string{"project_id", "context"}

// Collector emits structured logs and metrics at pipeline event-emit points. It
// is safe for concurrent use. Construct one with New and share it across
// contexts.
type Collector struct {
	log *slog.Logger

	// Ingestion (CTX-002) metrics.
	jobsStarted       *metrics.Counter
	jobsCompleted     *metrics.Counter
	jobsFailed        *metrics.Counter
	filesIndexed      *metrics.Counter
	filesSkipped      *metrics.Counter
	filesFailed       *metrics.Counter
	chunksCreated     *metrics.Counter
	chunksPruned      *metrics.Counter
	snapshotsPruned   *metrics.Counter
	embeddingsCreated *metrics.Counter
	embeddingsReused  *metrics.Counter
	ingestionDuration *metrics.Histogram

	// Retrieval & Generation (CTX-003) metrics.
	questionsTotal   *metrics.Counter
	retrievalLatency *metrics.Histogram
	rerankingLatency *metrics.Histogram
	llmLatency       *metrics.Histogram
	answerLatency    *metrics.Histogram
	llmTokenCount    *metrics.Counter
	llmCostUSD       *metrics.Counter
	answersTotal     *metrics.Counter
}

// New builds a Collector that logs to logger and registers its metric families on
// reg. A nil logger defaults to slog.Default(); reg must be non-nil.
func New(logger *slog.Logger, reg *metrics.Registry) *Collector {
	if logger == nil {
		logger = slog.Default()
	}
	c := &Collector{log: logger}

	c.jobsStarted = reg.NewCounter("ingestion_jobs_started_total", "Ingestion jobs started.", labelNames...)
	c.jobsCompleted = reg.NewCounter("ingestion_jobs_completed_total", "Ingestion jobs completed.", labelNames...)
	c.jobsFailed = reg.NewCounter("ingestion_jobs_failed_total", "Ingestion jobs that hard-failed.", labelNames...)
	c.filesIndexed = reg.NewCounter("ingestion_files_indexed_total", "Files successfully indexed.", labelNames...)
	c.filesSkipped = reg.NewCounter("ingestion_files_skipped_total", "Files skipped during ingestion.", labelNames...)
	c.filesFailed = reg.NewCounter("ingestion_files_failed_total", "Files that failed indexing.", labelNames...)
	c.chunksCreated = reg.NewCounter("ingestion_chunks_created_total", "Chunks created during ingestion.", labelNames...)
	c.chunksPruned = reg.NewCounter("ingestion_chunks_pruned_total", "Stale chunks pruned by retention (CMD-014).", labelNames...)
	c.snapshotsPruned = reg.NewCounter("ingestion_snapshots_pruned_total", "Snapshots pruned by retention (ADR-0018).", labelNames...)
	c.embeddingsCreated = reg.NewCounter("ingestion_embeddings_created_total", "Embeddings newly created.", labelNames...)
	c.embeddingsReused = reg.NewCounter("ingestion_embeddings_reused_total", "Embeddings reused from cache.", labelNames...)
	c.ingestionDuration = reg.NewHistogram("ingestion_duration_seconds", "Wall-clock duration of an ingestion job.", nil, labelNames...)

	c.questionsTotal = reg.NewCounter("retrieval_questions_total", "Questions submitted.", labelNames...)
	c.retrievalLatency = reg.NewHistogram("retrieval_latency_seconds", "Hybrid retrieval latency.", nil, labelNames...)
	c.rerankingLatency = reg.NewHistogram("reranking_latency_seconds", "Reranking latency.", nil, labelNames...)
	c.llmLatency = reg.NewHistogram("llm_latency_seconds", "LLM call latency.", nil, labelNames...)
	c.answerLatency = reg.NewHistogram("answer_latency_seconds", "End-to-end answer latency.", nil, labelNames...)
	c.llmTokenCount = reg.NewCounter("llm_token_count", "Total LLM tokens consumed.", labelNames...)
	c.llmCostUSD = reg.NewCounter("llm_cost_usd", "Total LLM cost in USD.", labelNames...)
	c.answersTotal = reg.NewCounter("retrieval_answers_total", "Answers generated.", labelNames...)

	return c
}

// IngestionResult carries the per-job aggregates emitted when an ingestion job
// finishes (AC-071).
type IngestionResult struct {
	JobID             string
	FilesIndexed      int
	FilesSkipped      int
	FilesFailed       int
	ChunksCreated     int
	EmbeddingsCreated int
	EmbeddingsReused  int
	Duration          time.Duration
}

// AnswerResult carries the telemetry emitted when an answer is generated
// (AC-072).
type AnswerResult struct {
	QuestionID       string
	Model            string
	RetrievalLatency time.Duration
	RerankingLatency time.Duration
	LLMLatency       time.Duration
	AnswerLatency    time.Duration
	TokenCount       int
	CostUSD          float64
}

// LLMParams describes the LLM call configuration logged before generation
// (AC-085: "LLM call parameters").
type LLMParams struct {
	Model       string
	MaxTokens   int
	Temperature float64
	PromptChars int
}

// --- Ingestion emit points (CTX-002) ---

// IngestionJobStarted records the start of an ingestion job.
func (c *Collector) IngestionJobStarted(ctx context.Context, projectID, jobID string) {
	c.jobsStarted.Inc(projectID, ctxIngestion)
	c.log.LogAttrs(ctx, slog.LevelInfo, "ingestion_job_started",
		slog.String("context", ctxIngestion),
		slog.String("project_id", projectID),
		slog.String("job_id", jobID))
}

// FileIndexed records one successfully indexed file.
func (c *Collector) FileIndexed(ctx context.Context, projectID, path string) {
	c.filesIndexed.Inc(projectID, ctxIngestion)
	c.log.LogAttrs(ctx, slog.LevelDebug, "file_indexed",
		slog.String("context", ctxIngestion),
		slog.String("project_id", projectID),
		slog.String("path", path))
}

// FileSkipped records one file skipped during ingestion.
func (c *Collector) FileSkipped(ctx context.Context, projectID, path, reason string) {
	c.filesSkipped.Inc(projectID, ctxIngestion)
	c.log.LogAttrs(ctx, slog.LevelDebug, "file_skipped",
		slog.String("context", ctxIngestion),
		slog.String("project_id", projectID),
		slog.String("path", path),
		slog.String("reason", reason))
}

// FileFailed records one file that failed indexing.
func (c *Collector) FileFailed(ctx context.Context, projectID, path, reason string) {
	c.filesFailed.Inc(projectID, ctxIngestion)
	c.log.LogAttrs(ctx, slog.LevelWarn, "file_failed",
		slog.String("context", ctxIngestion),
		slog.String("project_id", projectID),
		slog.String("path", path),
		slog.String("reason", reason))
}

// StaleChunkPruned records a retention prune (CMD-014 / ADR-0018): snapshots that
// fell out of the bounded retention window and the chunks they orphaned were
// removed from PostgreSQL. Counts are aggregated across the prune pass.
func (c *Collector) StaleChunkPruned(ctx context.Context, projectID string, snapshots, chunks int) {
	if snapshots > 0 {
		c.snapshotsPruned.Add(float64(snapshots), projectID, ctxIngestion)
	}
	if chunks > 0 {
		c.chunksPruned.Add(float64(chunks), projectID, ctxIngestion)
	}
	c.log.LogAttrs(ctx, slog.LevelInfo, "stale_chunks_pruned",
		slog.String("context", ctxIngestion),
		slog.String("project_id", projectID),
		slog.Int("snapshots_pruned", snapshots),
		slog.Int("chunks_pruned", chunks))
}

// IngestionJobFailed records a job-level hard failure (e.g. the clone failed
// before any file ran; AC-045). It is distinct from the per-file FileFailed
// counter so hard failures are independently observable.
func (c *Collector) IngestionJobFailed(ctx context.Context, projectID, jobID, reason string) {
	c.jobsFailed.Inc(projectID, ctxIngestion)
	c.log.LogAttrs(ctx, slog.LevelError, "ingestion_job_failed",
		slog.String("context", ctxIngestion),
		slog.String("project_id", projectID),
		slog.String("job_id", jobID),
		slog.String("reason", reason))
}

// IngestionJobCompleted records the full set of ingestion metrics for a finished
// job (AC-071): files indexed/skipped/failed, chunks, embeddings, and duration.
func (c *Collector) IngestionJobCompleted(ctx context.Context, projectID string, r IngestionResult) {
	c.recordIngestionResult(projectID, r)
	c.jobsCompleted.Inc(projectID, ctxIngestion)
	c.log.LogAttrs(ctx, slog.LevelInfo, "ingestion_job_completed",
		slog.String("context", ctxIngestion),
		slog.String("project_id", projectID),
		slog.String("job_id", r.JobID),
		slog.Int("files_indexed", r.FilesIndexed),
		slog.Int("files_skipped", r.FilesSkipped),
		slog.Int("files_failed", r.FilesFailed),
		slog.Int("chunks_created", r.ChunksCreated),
		slog.Int("embeddings_created", r.EmbeddingsCreated),
		slog.Int("embeddings_reused", r.EmbeddingsReused),
		slog.Int64("indexing_duration_ms", r.Duration.Milliseconds()))
}

// IngestionJobPartiallyFailed records a job that completed with file failures
// (AC-073): the failed-file counter is incremented by FilesFailed.
func (c *Collector) IngestionJobPartiallyFailed(ctx context.Context, projectID string, r IngestionResult) {
	c.recordIngestionResult(projectID, r)
	c.jobsCompleted.Inc(projectID, ctxIngestion)
	c.log.LogAttrs(ctx, slog.LevelWarn, "ingestion_job_partially_failed",
		slog.String("context", ctxIngestion),
		slog.String("project_id", projectID),
		slog.String("job_id", r.JobID),
		slog.Int("files_indexed", r.FilesIndexed),
		slog.Int("files_failed", r.FilesFailed),
		slog.Int64("indexing_duration_ms", r.Duration.Milliseconds()))
}

func (c *Collector) recordIngestionResult(projectID string, r IngestionResult) {
	c.filesIndexed.Add(float64(r.FilesIndexed), projectID, ctxIngestion)
	c.filesSkipped.Add(float64(r.FilesSkipped), projectID, ctxIngestion)
	c.filesFailed.Add(float64(r.FilesFailed), projectID, ctxIngestion)
	c.chunksCreated.Add(float64(r.ChunksCreated), projectID, ctxIngestion)
	c.embeddingsCreated.Add(float64(r.EmbeddingsCreated), projectID, ctxIngestion)
	c.embeddingsReused.Add(float64(r.EmbeddingsReused), projectID, ctxIngestion)
	c.ingestionDuration.Observe(r.Duration.Seconds(), projectID, ctxIngestion)
}

// --- Retrieval & generation emit points (CTX-003) ---

// QuestionSubmitted records a submitted question.
func (c *Collector) QuestionSubmitted(ctx context.Context, projectID, questionID string) {
	c.questionsTotal.Inc(projectID, ctxRetrieval)
	c.log.LogAttrs(ctx, slog.LevelInfo, "question_submitted",
		slog.String("context", ctxRetrieval),
		slog.String("project_id", projectID),
		slog.String("question_id", questionID))
}

// RetrievalQuery records the latency and result count of a hybrid retrieval query.
func (c *Collector) RetrievalQuery(ctx context.Context, projectID string, latency time.Duration, results int) {
	c.retrievalLatency.Observe(latency.Seconds(), projectID, ctxRetrieval)
	c.log.LogAttrs(ctx, slog.LevelInfo, "retrieval_query",
		slog.String("context", ctxRetrieval),
		slog.String("project_id", projectID),
		slog.Int64("retrieval_latency_ms", latency.Milliseconds()),
		slog.Int("results", results))
}

// Reranking records reranking latency.
func (c *Collector) Reranking(ctx context.Context, projectID string, latency time.Duration) {
	c.rerankingLatency.Observe(latency.Seconds(), projectID, ctxRetrieval)
	c.log.LogAttrs(ctx, slog.LevelInfo, "reranking",
		slog.String("context", ctxRetrieval),
		slog.String("project_id", projectID),
		slog.Int64("reranking_latency_ms", latency.Milliseconds()))
}

// ContextAssembly records the assembled context token budget usage.
func (c *Collector) ContextAssembly(ctx context.Context, projectID string, tokens int) {
	c.log.LogAttrs(ctx, slog.LevelInfo, "context_assembly",
		slog.String("context", ctxRetrieval),
		slog.String("project_id", projectID),
		slog.Int("assembled_tokens", tokens))
}

// LLMCall records the parameters of an LLM call before generation (AC-085).
func (c *Collector) LLMCall(ctx context.Context, projectID string, p LLMParams) {
	c.log.LogAttrs(ctx, slog.LevelInfo, "llm_call",
		slog.String("context", ctxRetrieval),
		slog.String("project_id", projectID),
		slog.String("llm_model", p.Model),
		slog.Int("max_tokens", p.MaxTokens),
		slog.Float64("temperature", p.Temperature),
		slog.Int("prompt_chars", p.PromptChars))
}

// AnswerGenerated records the full answer telemetry (AC-072 / AC-085): LLM
// latency, end-to-end answer latency, token count, cost, and the model.
//
// Retrieval and reranking latencies are intentionally NOT observed here;
// RetrievalQuery and Reranking already own those histograms. Recording them a
// second time inside AnswerGenerated would cause double-counting and inject a
// spurious 0 s sample when those fields are unset (e.g. in answer-only tests).
// The values are still written to the structured log for correlation.
func (c *Collector) AnswerGenerated(ctx context.Context, projectID string, a AnswerResult) {
	c.llmLatency.Observe(a.LLMLatency.Seconds(), projectID, ctxRetrieval)
	c.answerLatency.Observe(a.AnswerLatency.Seconds(), projectID, ctxRetrieval)
	c.llmTokenCount.Add(float64(a.TokenCount), projectID, ctxRetrieval)
	c.llmCostUSD.Add(a.CostUSD, projectID, ctxRetrieval)
	c.answersTotal.Inc(projectID, ctxRetrieval)

	c.log.LogAttrs(ctx, slog.LevelInfo, "answer_generated",
		slog.String("context", ctxRetrieval),
		slog.String("project_id", projectID),
		slog.String("question_id", a.QuestionID),
		slog.String("llm_model", a.Model),
		slog.Int64("retrieval_latency_ms", a.RetrievalLatency.Milliseconds()),
		slog.Int64("reranking_latency_ms", a.RerankingLatency.Milliseconds()),
		slog.Int64("llm_latency_ms", a.LLMLatency.Milliseconds()),
		slog.Int("token_count", a.TokenCount),
		slog.Float64("cost_usd", a.CostUSD))
}
