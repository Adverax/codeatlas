package worker

import "github.com/adverax/codeatlas/internal/observability/metrics"

// poolMetrics is the worker-pool utilisation + throughput instrumentation
// (NFR-008 observability). It registers gauges/counters on the worker's metrics
// registry (the same one the /metrics endpoint serves) and satisfies
// job.PoolMetrics so each worker reports when it starts and finishes a job.
//
// activeWorkers and inflightJobs track the same quantity by construction (one
// worker processes exactly one job at a time) and are exposed under both names so
// dashboards can reason about pool utilisation and queue drain separately.
type poolMetrics struct {
	activeWorkers *metrics.Gauge
	inflightJobs  *metrics.Gauge
	processed     *metrics.Counter
}

// newPoolMetrics registers the pool metric families on reg and records the static
// pool size. size is the configured number of worker loops (NFR-008 ≥10).
func newPoolMetrics(reg *metrics.Registry, size int) *poolMetrics {
	poolSize := reg.NewGauge("ingestion_pool_workers", "Configured ingestion worker-pool size (NFR-008).")
	poolSize.Set(float64(size))
	return &poolMetrics{
		activeWorkers: reg.NewGauge("ingestion_pool_active_workers", "Ingestion workers currently processing a job."),
		inflightJobs:  reg.NewGauge("ingestion_inflight_jobs", "Ingestion jobs currently being processed by the pool."),
		processed:     reg.NewCounter("ingestion_pool_jobs_processed_total", "Ingestion jobs processed by the worker pool, by terminal queue outcome.", "outcome"),
	}
}

// JobStarted marks a worker entering job processing (utilisation +1).
func (m *poolMetrics) JobStarted() {
	m.activeWorkers.Add(1)
	m.inflightJobs.Add(1)
}

// JobFinished marks a worker leaving job processing and counts throughput. acked
// distinguishes a completed (acked) job from a requeued (nacked) one.
func (m *poolMetrics) JobFinished(acked bool) {
	m.activeWorkers.Add(-1)
	m.inflightJobs.Add(-1)
	if acked {
		m.processed.Inc("acked")
	} else {
		m.processed.Inc("nacked")
	}
}
