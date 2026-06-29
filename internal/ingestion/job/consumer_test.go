package job_test

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/adverax/codeatlas/internal/ingestion/job"
	platformevents "github.com/adverax/codeatlas/internal/platform/events"
)

// fakeQueue records enqueued job ids (idempotently, like the Redis adapter).
type fakeQueue struct {
	mu    sync.Mutex
	ids   []string
	known map[string]bool
}

func newFakeQueue() *fakeQueue { return &fakeQueue{known: map[string]bool{}} }

func (q *fakeQueue) Enqueue(_ context.Context, jobID string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.known[jobID] {
		return nil
	}
	q.known[jobID] = true
	q.ids = append(q.ids, jobID)
	return nil
}

func (q *fakeQueue) count() int { q.mu.Lock(); defer q.mu.Unlock(); return len(q.ids) }

func repoConnectedEvent(t *testing.T, eventID, projectID string) platformevents.Event {
	t.Helper()
	payload, _ := json.Marshal(map[string]string{
		"project_id":     projectID,
		"repository_url": "https://example.com/" + projectID + ".git",
		"branch":         "main",
		"token_ref":      "repository_connections/" + projectID,
	})
	return platformevents.Event{
		EventID:       eventID,
		EventType:     "project.repository_connected",
		AggregateType: "Project",
		AggregateID:   projectID,
		Payload:       payload,
	}
}

// TestConsumer_IdempotentConsumption: redelivery of the same trigger event (at-
// least-once delivery) must not start a duplicate job.
func TestConsumer_IdempotentConsumption(t *testing.T) {
	store := newMemStore()
	q := newFakeQueue()
	c := job.NewConsumer(store, q, store, nil, nil)

	e := repoConnectedEvent(t, "evt-42", "p1")

	// Deliver the same event three times.
	for i := 0; i < 3; i++ {
		if err := c.HandleRepositoryConnected(context.Background(), e); err != nil {
			t.Fatalf("delivery %d: %v", i, err)
		}
	}

	if got := len(store.jobs); got != 1 {
		t.Errorf("jobs created = %d, want 1 (idempotent)", got)
	}
	// The job id is deterministic, so the queue dedupes redundant enqueues.
	if got := q.count(); got != 1 {
		t.Errorf("enqueued ids = %d, want 1", got)
	}
}

// TestConsumer_ConcurrentDuplicateDeliveriesStartOneJob: two simultaneous
// deliveries of the SAME trigger event (at-least-once redelivery racing across
// two relay workers) must start exactly ONE job. This exercises the
// ErrDuplicateTrigger conflict-handling path under concurrency: CreateJob is
// serialized by the store's trigger uniqueness guard (the in-memory fake mirrors
// the DB's `trigger_event_id UNIQUE` / ON CONFLICT DO NOTHING, which is exercised
// end-to-end against the real database in
// jobpg.TestIntegration_CreateJob_IdempotentAndStartOutboxSameTx). The loser of
// the race sees ErrDuplicateTrigger, treats it as success, and still ensures the
// job is enqueued (idempotent enqueue) — so the queue holds exactly one id.
func TestConsumer_ConcurrentDuplicateDeliveriesStartOneJob(t *testing.T) {
	store := newMemStore()
	q := newFakeQueue()
	c := job.NewConsumer(store, q, store, nil, nil)

	e := repoConnectedEvent(t, "evt-concurrent", "p-race")

	const n = 8
	var wg sync.WaitGroup
	errs := make([]error, n)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start // line them up so the deliveries genuinely race
			errs[i] = c.HandleRepositoryConnected(context.Background(), e)
		}(i)
	}
	close(start)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("delivery %d errored: %v", i, err)
		}
	}
	if got := len(store.jobs); got != 1 {
		t.Errorf("jobs created = %d, want 1 (idempotent under concurrency)", got)
	}
	if got := q.count(); got != 1 {
		t.Errorf("enqueued ids = %d, want 1", got)
	}
}

// TestIngestion_Returns202ImmediatelyForLargeRepo covers AC-043: consumption is
// asynchronous — handling the trigger creates+enqueues a job and returns at once
// WITHOUT running the (potentially long) pipeline. The pipeline runs later on a
// worker, so the connect API can answer 202 immediately.
func TestIngestion_Returns202ImmediatelyForLargeRepo(t *testing.T) {
	store := newMemStore()
	q := newFakeQueue()
	c := job.NewConsumer(store, q, store, nil, nil)

	if err := c.HandleRepositoryConnected(context.Background(), repoConnectedEvent(t, "evt-1", "big")); err != nil {
		t.Fatalf("handle: %v", err)
	}

	// A job is queued for asynchronous processing...
	if q.count() != 1 {
		t.Fatalf("job not enqueued for async processing")
	}
	// ...and the job is still pending (no clone/parse/embed happened inline).
	for _, j := range store.jobs {
		if j.Status() != job.StatusPending {
			t.Errorf("job status = %q, want pending (pipeline must not run inline)", j.Status())
		}
	}
	// No lifecycle events were emitted synchronously by consumption.
	if len(store.allEvents()) != 0 {
		t.Errorf("consumption emitted %d events inline, want 0 (async)", len(store.allEvents()))
	}
}

// TestConsumer_ReindexUsesConnectionResolver: POL-002 trigger carries only
// project_id; the consumer resolves repo coordinates via the connection port.
func TestConsumer_ReindexUsesConnectionResolver(t *testing.T) {
	store := newMemStore()
	q := newFakeQueue()
	c := job.NewConsumer(store, q, store, nil, nil)

	payload, _ := json.Marshal(map[string]string{"project_id": "p9"})
	e := platformevents.Event{
		EventID:       "reidx-1",
		EventType:     "project.reindex_triggered",
		AggregateType: "Project",
		AggregateID:   "p9",
		Payload:       payload,
	}
	if err := c.HandleReindexTriggered(context.Background(), e); err != nil {
		t.Fatalf("handle reindex: %v", err)
	}
	if len(store.jobs) != 1 || q.count() != 1 {
		t.Fatalf("reindex did not create/enqueue a job")
	}
	for _, j := range store.jobs {
		if j.TriggerReason() != job.TriggerReindexTriggered {
			t.Errorf("trigger reason = %q, want reindex_triggered", j.TriggerReason())
		}
	}
}
