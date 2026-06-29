package job_test

import (
	"testing"
	"time"

	"github.com/adverax/codeatlas/internal/ingestion/job"
)

func newRunning(t *testing.T) job.IngestionJob {
	t.Helper()
	j, err := job.New(job.NewParams{
		ID:             "job-1",
		ProjectID:      "proj-1",
		TriggerEventID: "evt-1",
		TriggerReason:  job.TriggerRepositoryConnected,
		RepositoryURL:  "https://example.com/repo.git",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := j.Start("commit-abc", time.Now()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	return j
}

func TestNew_ValidatesRequiredFields(t *testing.T) {
	cases := []job.NewParams{
		{ProjectID: "p", TriggerEventID: "e", TriggerReason: job.TriggerRepositoryConnected},      // no ID
		{ID: "j", TriggerEventID: "e", TriggerReason: job.TriggerRepositoryConnected},             // no project
		{ID: "j", ProjectID: "p", TriggerReason: job.TriggerRepositoryConnected},                  // no trigger event
		{ID: "j", ProjectID: "p", TriggerEventID: "e", TriggerReason: job.TriggerReason("bogus")}, // bad reason
	}
	for i, c := range cases {
		if _, err := job.New(c); err == nil {
			t.Errorf("case %d: expected error, got nil", i)
		}
	}
}

// TestComplete_NoFailures_Completed: a clean run completes with a snapshot.
func TestComplete_NoFailures_Completed(t *testing.T) {
	j := newRunning(t)
	if err := j.RecordIndexed(job.FileOutcome{Path: "a.go", ChunkCount: 2}); err != nil {
		t.Fatalf("RecordIndexed: %v", err)
	}
	status, err := j.Complete("snap-1", time.Now())
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if status != job.StatusCompleted {
		t.Errorf("status = %q, want completed", status)
	}
	if j.SnapshotID() != "snap-1" {
		t.Errorf("snapshot = %q, want snap-1", j.SnapshotID())
	}
}

// TestComplete_WithFailure_PartiallyFailed covers AC-047 at the aggregate level.
func TestComplete_WithFailure_PartiallyFailed(t *testing.T) {
	j := newRunning(t)
	_ = j.RecordIndexed(job.FileOutcome{Path: "a.go"})
	if err := j.RecordFailed(job.FileOutcome{Path: "b.go", Parser: "go_ast", ErrorMessage: "syntax error"}); err != nil {
		t.Fatalf("RecordFailed: %v", err)
	}
	status, err := j.Complete("snap-1", time.Now())
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if status != job.StatusPartiallyFailed {
		t.Errorf("status = %q, want partially_failed", status)
	}
	if got := len(j.FailedOutcomes()); got != 1 {
		t.Errorf("failed outcomes = %d, want 1", got)
	}
}

// TestRecordFailed_RejectsIncompleteRecord enforces INV-004 at record time.
func TestRecordFailed_RejectsIncompleteRecord(t *testing.T) {
	j := newRunning(t)
	bad := []job.FileOutcome{
		{Parser: "go_ast", ErrorMessage: "x"}, // no path
		{Path: "a.go", ErrorMessage: "x"},     // no parser
		{Path: "a.go", Parser: "go_ast"},      // no error message
	}
	for i, o := range bad {
		if err := j.RecordFailed(o); err == nil {
			t.Errorf("case %d: expected ErrIncompleteFailureRecord, got nil", i)
		}
	}
}

// TestComplete_RequiresSnapshot enforces INV-005.
func TestComplete_RequiresSnapshot(t *testing.T) {
	j := newRunning(t)
	if _, err := j.Complete("", time.Now()); err == nil {
		t.Fatal("expected ErrSnapshotRequired for empty snapshot id")
	}
}
