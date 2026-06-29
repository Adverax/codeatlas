package projectmanagement

import (
	"errors"
	"net/http"

	"github.com/adverax/codeatlas/internal/projectmanagement/config"
	"github.com/adverax/codeatlas/internal/projectmanagement/githost"
	"github.com/adverax/codeatlas/internal/projectmanagement/project"
	"github.com/adverax/codeatlas/internal/projectmanagement/repository"
)

// Error is a structured application error carrying a stable API error code and
// the HTTP status the handler should return.
type Error struct {
	Code    string
	Message string
	Status  int
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

func newErr(code, message string, status int) *Error {
	return &Error{Code: code, Message: message, Status: status}
}

// ErrProjectNotFound is returned by the persistence adapter when a project does
// not exist. It maps to HTTP 404.
var ErrProjectNotFound = newErr("project_not_found", "project not found", http.StatusNotFound)

// toError translates a domain/infra error into a structured *Error with the
// correct API error code and HTTP status. Unrecognised errors are returned
// unchanged (handlers treat them as 500).
func toError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, githost.ErrRepositoryNotFound):
		return newErr("repository_not_found", "repository not found or inaccessible", http.StatusUnprocessableEntity)
	case errors.Is(err, githost.ErrGitHostUnavailable):
		return newErr("git_host_unavailable", "git host is unavailable", http.StatusServiceUnavailable)
	case errors.Is(err, githost.ErrInvalidRepositoryURL):
		return newErr("invalid_repository_url", "repository url is invalid", http.StatusUnprocessableEntity)
	case errors.Is(err, repository.ErrCipherUnavailable):
		return newErr("encryption_unavailable", "repository PAT encryption key is not configured", http.StatusServiceUnavailable)
	case errors.Is(err, project.ErrRepositoryURLRequired), errors.Is(err, repository.ErrRepositoryURLRequired):
		return newErr("repository_url_required", "repository_url must be set before ingestion", http.StatusUnprocessableEntity)
	case errors.Is(err, config.ErrInvalidPolicyValue):
		return newErr("invalid_policy_value", "invalid llm data policy value", http.StatusUnprocessableEntity)
	case errors.Is(err, config.ErrInvalidExclusionPattern):
		return newErr("invalid_exclusion_pattern", "exclusion pattern is syntactically invalid", http.StatusUnprocessableEntity)
	case errors.Is(err, project.ErrNameRequired),
		errors.Is(err, project.ErrOrganizationRequired),
		errors.Is(err, project.ErrOwnerRequired),
		errors.Is(err, repository.ErrTokenRequired):
		return newErr("invalid_request", err.Error(), http.StatusBadRequest)
	default:
		var e *Error
		if errors.As(err, &e) {
			return e
		}
		return err
	}
}

// AsError extracts a structured *Error from err, if present.
func AsError(err error) (*Error, bool) {
	var e *Error
	if errors.As(err, &e) {
		return e, true
	}
	return nil, false
}
