package project

import (
	"errors"
	"strings"
	"testing"
	"testing/quick"
)

func mustNew(t *testing.T) Project {
	t.Helper()
	p, err := New("p-1", "Atlas", "org-1", "user-1")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return p
}

func TestNew_Validation(t *testing.T) {
	tests := []struct {
		name    string
		pName   string
		org     string
		owner   string
		wantErr error
	}{
		{"ok", "Atlas", "org", "user", nil},
		{"trims and rejects blank name", "   ", "org", "user", ErrNameRequired},
		{"missing org", "Atlas", "", "user", ErrOrganizationRequired},
		{"missing owner", "Atlas", "org", "  ", ErrOwnerRequired},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := New("id", tt.pName, tt.org, tt.owner)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if tt.wantErr == nil && p.Status != StatusPending {
				t.Fatalf("new project status = %q, want pending", p.Status)
			}
		})
	}
}

// AC-086: a project whose only completed IngestionJob is removed is no longer
// "indexed".
func TestProject_StatusNotIndexedWithoutCompletedJob(t *testing.T) {
	p := mustNew(t)
	if err := p.MarkIndexed(CompletedJob{JobID: "job-1", SnapshotID: "snap-1"}); err != nil {
		t.Fatalf("MarkIndexed: %v", err)
	}
	if !p.IsIndexed() || p.Status != StatusIndexed {
		t.Fatalf("expected indexed after MarkIndexed, got status=%q indexed=%v", p.Status, p.IsIndexed())
	}

	p.RemoveCompletedJob()

	if p.Status == StatusIndexed {
		t.Errorf("status still indexed after removing completed job")
	}
	if p.IsIndexed() {
		t.Errorf("IsIndexed() true after removing completed job")
	}
}

// AC-087: ingestion is blocked when repository_url is empty.
func TestProject_IngestionBlockedWhenRepositoryURLEmpty(t *testing.T) {
	p := mustNew(t)
	if err := p.EnsureCanStartIngestion(); !errors.Is(err, ErrRepositoryURLRequired) {
		t.Fatalf("empty repo url: err = %v, want ErrRepositoryURLRequired", err)
	}
	if err := p.ConnectRepository("https://github.com/acme/repo"); err != nil {
		t.Fatalf("ConnectRepository: %v", err)
	}
	if err := p.EnsureCanStartIngestion(); err != nil {
		t.Fatalf("after connect: EnsureCanStartIngestion err = %v, want nil", err)
	}
}

// Property test for INV-001: a Project is "indexed" if and only if it carries a
// valid completed-job witness; invalid jobs never index, and removal always
// un-indexes.
func TestProperty_INV001_IndexedRequiresCompletedJob(t *testing.T) {
	indexedImpliesWitness := func(jobID, snapshotID string) bool {
		p := Project{ID: "p", Name: "n", OrganizationID: "o", OwnerUserID: "u", Status: StatusPending}
		job := CompletedJob{JobID: jobID, SnapshotID: snapshotID}
		err := p.MarkIndexed(job)

		valid := strings.TrimSpace(jobID) != "" && strings.TrimSpace(snapshotID) != ""
		if valid {
			if err != nil || p.Status != StatusIndexed || !p.IsIndexed() {
				return false
			}
			// Removing the witness must drop the indexed status.
			p.RemoveCompletedJob()
			return p.Status != StatusIndexed && !p.IsIndexed()
		}
		// Invalid job: rejected and never indexed.
		return errors.Is(err, ErrInvalidSnapshot) && p.Status != StatusIndexed && !p.IsIndexed()
	}
	if err := quick.Check(indexedImpliesWitness, &quick.Config{MaxCount: 500}); err != nil {
		t.Fatal(err)
	}
}

// Property test for INV-002: EnsureCanStartIngestion succeeds exactly when the
// repository_url is non-blank.
func TestProperty_INV002_IngestionNeedsRepositoryURL(t *testing.T) {
	f := func(url string) bool {
		p := Project{ID: "p", Status: StatusPending, RepositoryURL: url}
		err := p.EnsureCanStartIngestion()
		if strings.TrimSpace(url) == "" {
			return errors.Is(err, ErrRepositoryURLRequired)
		}
		return err == nil
	}
	if err := quick.Check(f, &quick.Config{MaxCount: 500}); err != nil {
		t.Fatal(err)
	}
}
