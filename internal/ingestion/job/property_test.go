package job_test

import (
	"math/rand"
	"testing"
	"time"

	"github.com/adverax/codeatlas/internal/ingestion/job"
)

// Property tests for the AGG-002 invariants (forge:engineering-standards §6: a
// property test per invariant). Each property is checked over many randomly
// generated job histories.

const propIterations = 400

func randomReason(r *rand.Rand) job.TriggerReason {
	if r.Intn(2) == 0 {
		return job.TriggerRepositoryConnected
	}
	return job.TriggerReindexTriggered
}

// buildRandomRunningJob constructs a running job and applies a random sequence of
// file outcomes, returning the job and the number of failed files recorded.
func buildRandomRunningJob(t *testing.T, r *rand.Rand) (job.IngestionJob, int) {
	t.Helper()
	j, err := job.New(job.NewParams{
		ID: "j", ProjectID: "p", TriggerEventID: "e",
		TriggerReason: randomReason(r),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := j.Start("c", time.Now()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	failed := 0
	n := r.Intn(20)
	for i := 0; i < n; i++ {
		switch r.Intn(3) {
		case 0:
			_ = j.RecordIndexed(job.FileOutcome{Path: "f"})
		case 1:
			_ = j.RecordSkipped(job.FileOutcome{Path: "f", SkipReason: "excluded"})
		case 2:
			if err := j.RecordFailed(job.FileOutcome{Path: "f", Parser: "go_ast", ErrorMessage: "boom"}); err == nil {
				failed++
			}
		}
	}
	return j, failed
}

// TestProperty_INV003_TerminalStateFrozen: once terminal, no mutation succeeds
// and the status never changes.
func TestProperty_INV003_TerminalStateFrozen(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	for iter := 0; iter < propIterations; iter++ {
		j, _ := buildRandomRunningJob(t, r)
		// Drive to a terminal state: complete (with snapshot) or fail.
		if r.Intn(2) == 0 {
			if _, err := j.Complete("snap", time.Now()); err != nil {
				t.Fatalf("Complete: %v", err)
			}
		} else {
			if err := j.Fail(time.Now()); err != nil {
				t.Fatalf("Fail: %v", err)
			}
		}
		terminal := j.Status()
		if !terminal.IsTerminal() {
			t.Fatalf("expected terminal status, got %q", terminal)
		}

		// Every mutation must be rejected and leave the status unchanged.
		if err := j.Start("c2", time.Now()); err == nil {
			t.Error("Start succeeded on terminal job")
		}
		if err := j.RecordIndexed(job.FileOutcome{Path: "x"}); err == nil {
			t.Error("RecordIndexed succeeded on terminal job")
		}
		if err := j.RecordSkipped(job.FileOutcome{Path: "x", SkipReason: "excluded"}); err == nil {
			t.Error("RecordSkipped succeeded on terminal job")
		}
		if err := j.RecordFailed(job.FileOutcome{Path: "x", Parser: "p", ErrorMessage: "e"}); err == nil {
			t.Error("RecordFailed succeeded on terminal job")
		}
		if _, err := j.Complete("snap2", time.Now()); err == nil {
			t.Error("Complete succeeded on terminal job")
		}
		if err := j.Fail(time.Now()); err == nil {
			t.Error("Fail succeeded on terminal job")
		}
		if j.Status() != terminal {
			t.Errorf("terminal status mutated from %q to %q", terminal, j.Status())
		}
	}
}

// TestProperty_INV004_FailedFilesRecordedBeforeTerminal: every failed file is
// present with a complete record (path, parser, error, timestamp), and the
// failed-record count equals the FilesFailed counter, at the moment of
// completion.
func TestProperty_INV004_FailedFilesRecordedBeforeTerminal(t *testing.T) {
	r := rand.New(rand.NewSource(2))
	for iter := 0; iter < propIterations; iter++ {
		j, failed := buildRandomRunningJob(t, r)
		if _, err := j.Complete("snap", time.Now()); err != nil {
			t.Fatalf("Complete: %v", err)
		}
		records := j.FailedOutcomes()
		if len(records) != failed {
			t.Fatalf("failed records = %d, want %d", len(records), failed)
		}
		if j.Counts().FilesFailed != failed {
			t.Fatalf("FilesFailed counter = %d, want %d", j.Counts().FilesFailed, failed)
		}
		for _, rec := range records {
			if rec.Path == "" || rec.Parser == "" || rec.ErrorMessage == "" || rec.RecordedAt.IsZero() {
				t.Errorf("incomplete failed record: %+v", rec)
			}
		}
	}
}

// TestProperty_INV005_CompletedHasSnapshot: a job that reaches "completed" always
// carries a non-null snapshot_id; Complete with an empty snapshot is always
// rejected.
func TestProperty_INV005_CompletedHasSnapshot(t *testing.T) {
	r := rand.New(rand.NewSource(3))
	for iter := 0; iter < propIterations; iter++ {
		j, _ := buildRandomRunningJob(t, r)

		// Empty snapshot is always rejected and never transitions the job.
		if _, err := j.Complete("", time.Now()); err == nil {
			t.Fatal("Complete with empty snapshot succeeded")
		}
		if j.Status().IsTerminal() {
			t.Fatal("job became terminal after a rejected Complete")
		}

		status, err := j.Complete("snap", time.Now())
		if err != nil {
			t.Fatalf("Complete: %v", err)
		}
		if status == job.StatusCompleted && j.SnapshotID() == "" {
			t.Error("completed job has empty snapshot id")
		}
		if status == job.StatusPartiallyFailed && j.SnapshotID() == "" {
			t.Error("partially_failed job has empty snapshot id")
		}
	}
}
