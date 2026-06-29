// Package githost is the Git Host anti-corruption layer (COMP-003 Git Host ACL)
// over the external Git host provider EXT-001 (ADR-0001).
//
// The Provider port is deliberately host-agnostic so additional hosts (GitLab,
// Bitbucket, Gitea) can be added as adapters without touching domain logic. The
// MVP ships a single GitHub adapter (URL + PAT, metadata via the GitHub REST
// API). The ACL translates host transport failures into the two structured
// domain errors the application layer maps to API error codes:
//
//   - ErrRepositoryNotFound -> "repository_not_found" (HTTP 422, AC-002)
//   - ErrGitHostUnavailable -> "git_host_unavailable" (HTTP 503, AC-003)
package githost

import (
	"context"
	"errors"
)

// RepoMetadata is the host-agnostic repository metadata returned by the ACL.
type RepoMetadata struct {
	DefaultBranch string
	Languages     []string
	Private       bool
	// CanonicalURL is the normalised repository URL as built by the adapter after
	// parsing and validating the caller-supplied raw URL.  It is guaranteed to
	// contain no userinfo, no query string, no fragment, and no path traversal.
	// Callers must persist and emit this value instead of the raw input.
	CanonicalURL string
}

// Provider is the GitHostProvider port (ADR-0001).
type Provider interface {
	// ValidateRepository confirms the repository at repoURL is reachable with the
	// supplied token and returns its metadata. It must return ErrRepositoryNotFound
	// for a missing/inaccessible repository and ErrGitHostUnavailable for transport
	// failures (timeout, 5xx). Implementations must honour ctx cancellation and
	// must never log the token.
	ValidateRepository(ctx context.Context, repoURL, token string) (RepoMetadata, error)
}

var (
	// ErrRepositoryNotFound: the host reported the repository as missing or the
	// credential cannot access it (HTTP 404/401/403). Maps to repository_not_found.
	ErrRepositoryNotFound = errors.New("githost: repository not found or inaccessible")
	// ErrGitHostUnavailable: the host could not be reached (timeout, connection
	// error, or 5xx). Maps to git_host_unavailable.
	ErrGitHostUnavailable = errors.New("githost: git host unavailable")
	// ErrInvalidRepositoryURL: the URL is not a valid repository URL for the adapter.
	ErrInvalidRepositoryURL = errors.New("githost: invalid repository url")
)
