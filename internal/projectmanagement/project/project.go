// Package project holds the Project aggregate (AGG-001, COMP-001 Project Service)
// of the CTX-001 Project Management bounded context.
//
// The aggregate owns the indexing lifecycle and enforces its own invariants:
//
//   - INV-001: a Project is "indexed" only while it carries a completed
//     IngestionJob referencing a valid snapshot_id. Removing that job reverts the
//     status away from "indexed" (AC-086).
//   - INV-002: a Project's repository_url must be non-empty before an
//     IngestionJob may be started for it (AC-087).
//
// The aggregate is pure domain logic — no persistence, no transport — so its
// invariants can be exercised by property tests without infrastructure.
package project

import (
	"errors"
	"strings"
	"time"
)

// Status is the project indexing lifecycle state.
type Status string

const (
	// StatusPending is the initial state and the state a project reverts to when
	// it has no completed IngestionJob (INV-001).
	StatusPending Status = "pending"
	// StatusIndexing means an IngestionJob is currently running.
	StatusIndexing Status = "indexing"
	// StatusIndexed means at least one IngestionJob completed against a valid
	// snapshot (INV-001).
	StatusIndexed Status = "indexed"
	// StatusFailed means the most recent IngestionJob failed.
	StatusFailed Status = "failed"
)

// Domain errors. Callers map these to API error codes via the application layer.
var (
	ErrNameRequired          = errors.New("project: name is required")
	ErrOrganizationRequired  = errors.New("project: organization_id is required")
	ErrOwnerRequired         = errors.New("project: owner_user_id is required")
	ErrRepositoryURLRequired = errors.New("project: repository_url is required") // INV-002
	ErrInvalidSnapshot       = errors.New("project: completed job requires a valid job_id and snapshot_id")
)

// CompletedJob references the completed IngestionJob (owned by CTX-002) that makes
// a Project "indexed". It is the INV-001 witness held inside the aggregate.
type CompletedJob struct {
	JobID      string
	SnapshotID string
}

func (j CompletedJob) valid() bool {
	return strings.TrimSpace(j.JobID) != "" && strings.TrimSpace(j.SnapshotID) != ""
}

// Project is the AGG-001 aggregate root.
type Project struct {
	ID             string
	Name           string
	OrganizationID string
	OwnerUserID    string
	RepositoryURL  string
	Status         Status
	CreatedAt      time.Time
	UpdatedAt      time.Time

	// completed is the INV-001 witness; nil means the project has no completed
	// IngestionJob and therefore must not be "indexed".
	completed *CompletedJob
}

// New constructs a pending Project, enforcing the identity invariants.
func New(id, name, organizationID, ownerUserID string) (Project, error) {
	now := time.Now().UTC()
	p := Project{
		ID:             strings.TrimSpace(id),
		Name:           strings.TrimSpace(name),
		OrganizationID: strings.TrimSpace(organizationID),
		OwnerUserID:    strings.TrimSpace(ownerUserID),
		Status:         StatusPending,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	if p.Name == "" {
		return Project{}, ErrNameRequired
	}
	if p.OrganizationID == "" {
		return Project{}, ErrOrganizationRequired
	}
	if p.OwnerUserID == "" {
		return Project{}, ErrOwnerRequired
	}
	return p, nil
}

// Rehydrate rebuilds a Project from persisted state. completed may be nil.
func Rehydrate(id, name, organizationID, ownerUserID, repositoryURL string, status Status, completed *CompletedJob, createdAt, updatedAt time.Time) Project {
	p := Project{
		ID:             id,
		Name:           name,
		OrganizationID: organizationID,
		OwnerUserID:    ownerUserID,
		RepositoryURL:  repositoryURL,
		Status:         status,
		CreatedAt:      createdAt,
		UpdatedAt:      updatedAt,
	}
	if completed != nil && completed.valid() {
		c := *completed
		p.completed = &c
	}
	return p
}

// ConnectRepository sets the repository URL (INV-002 precondition for ingestion).
func (p *Project) ConnectRepository(repositoryURL string) error {
	repositoryURL = strings.TrimSpace(repositoryURL)
	if repositoryURL == "" {
		return ErrRepositoryURLRequired
	}
	p.RepositoryURL = repositoryURL
	p.touch()
	return nil
}

// EnsureCanStartIngestion enforces INV-002: ingestion may only start when the
// repository_url is non-empty (AC-087).
func (p Project) EnsureCanStartIngestion() error {
	if strings.TrimSpace(p.RepositoryURL) == "" {
		return ErrRepositoryURLRequired
	}
	return nil
}

// MarkIndexed records the completed IngestionJob and transitions to "indexed".
// It rejects an invalid job, preserving INV-001.
func (p *Project) MarkIndexed(job CompletedJob) error {
	if !job.valid() {
		return ErrInvalidSnapshot
	}
	c := job
	p.completed = &c
	p.Status = StatusIndexed
	p.touch()
	return nil
}

// RemoveCompletedJob drops the completed-job witness; the project can no longer be
// "indexed" and reverts to "pending" (INV-001, AC-086).
func (p *Project) RemoveCompletedJob() {
	p.completed = nil
	if p.Status == StatusIndexed {
		p.Status = StatusPending
	}
	p.touch()
}

// CompletedJob returns the completed-job witness, if any.
func (p Project) CompletedJob() (CompletedJob, bool) {
	if p.completed == nil {
		return CompletedJob{}, false
	}
	return *p.completed, true
}

// IsIndexed is the invariant-checked predicate for INV-001: a project is indexed
// only when its status says so AND it holds a valid completed-job witness.
func (p Project) IsIndexed() bool {
	return p.Status == StatusIndexed && p.completed != nil && p.completed.valid()
}

func (p *Project) touch() { p.UpdatedAt = time.Now().UTC() }
