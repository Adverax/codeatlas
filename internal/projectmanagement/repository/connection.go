// Package repository holds the RepositoryConnection aggregate (COMP-002
// Repository Connection Manager) of CTX-001.
//
// A RepositoryConnection binds a Git repository (URL + branch) and an access
// credential to a Project. The personal access token (PAT) is encrypted at rest
// via a Cipher and the plaintext is never stored (FR-001, NFR-005).
package repository

import (
	"errors"
	"strings"
	"time"
)

var (
	// ErrRepositoryURLRequired enforces INV-002 at the connection boundary.
	ErrRepositoryURLRequired = errors.New("repository: repository_url is required")
	// ErrTokenRequired is returned when no access token is supplied.
	ErrTokenRequired = errors.New("repository: access token is required")
)

// Connection is the RepositoryConnection aggregate root.
type Connection struct {
	ProjectID      string
	RepositoryURL  string
	Branch         string
	EncryptedToken []byte
	ConnectedAt    time.Time
}

// NewConnection validates the inputs and encrypts the PAT before returning the
// aggregate. The plaintext token is consumed here and never retained.
func NewConnection(projectID, repositoryURL, branch, token string, c Cipher) (Connection, error) {
	repositoryURL = strings.TrimSpace(repositoryURL)
	if repositoryURL == "" {
		return Connection{}, ErrRepositoryURLRequired
	}
	if strings.TrimSpace(token) == "" {
		return Connection{}, ErrTokenRequired
	}
	enc, err := c.Encrypt([]byte(token))
	if err != nil {
		return Connection{}, err
	}
	return Connection{
		ProjectID:      projectID,
		RepositoryURL:  repositoryURL,
		Branch:         strings.TrimSpace(branch),
		EncryptedToken: enc,
		ConnectedAt:    time.Now().UTC(),
	}, nil
}

// Token decrypts and returns the PAT. Callers must not log the result.
func (c Connection) Token(ci Cipher) (string, error) {
	b, err := ci.Decrypt(c.EncryptedToken)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// TokenRef is the opaque, secret-free reference to where the encrypted PAT lives,
// suitable for inclusion in the RepositoryConnected event payload (EVT-002).
func (c Connection) TokenRef() string {
	return "repository_connections/" + c.ProjectID
}
