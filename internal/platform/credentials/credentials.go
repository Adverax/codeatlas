// Package credentials is a platform-level (shared-kernel) seam that resolves an
// opaque token_ref into a decrypted repository credential.
//
// It exists to break a cross-context coupling: a repository PAT is stored
// ENCRYPTED in CTX-001's repository_connections table, and secrets must never
// travel inside domain events (RepositoryConnected carries only token_ref, never
// the token). The Ingestion context (CTX-002) needs the plaintext token to clone
// a private repository, but it must not import CTX-001 (NFR-007). This package
// lives under internal/platform — the shared kernel both contexts may depend on —
// so ingestion resolves token_ref → token through a port without crossing a
// bounded-context boundary and without ever putting the secret in an event.
//
// The token_ref grammar is "repository_connections/<project_id>", matching the
// reference CTX-001 mints on its repository_connections row. The Postgres-backed
// adapter reads the encrypted_token column and decrypts it with the shared
// AES-256-GCM key (CODEATLAS_PROJECTS_ENCRYPTION_KEY). The resulting plaintext is
// returned to the caller and must never be logged or persisted.
package credentials

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrNotFound is returned when a token_ref does not resolve to a stored
// credential (e.g. the repository connection was deleted).
var ErrNotFound = errors.New("credentials: token_ref not found")

// ErrMalformedRef is returned when a token_ref does not match the expected
// "repository_connections/<project_id>" grammar.
var ErrMalformedRef = errors.New("credentials: malformed token_ref")

// tokenRefPrefix is the only token_ref namespace this resolver understands.
const tokenRefPrefix = "repository_connections/"

// Resolver maps an opaque token_ref to a decrypted credential. Implementations
// must never log or persist the returned plaintext (NFR-005). A nil/empty result
// is never returned alongside a nil error.
type Resolver interface {
	Resolve(ctx context.Context, tokenRef string) (string, error)
}

// Decrypter opens ciphertext sealed at rest by CTX-001. It is satisfied by the
// AES-256-GCM cipher in this package; kept as an interface so tests can inject a
// deterministic fake without a real key.
type Decrypter interface {
	Decrypt(ciphertext []byte) ([]byte, error)
}

// PgResolver resolves token_ref against the shared repository_connections table.
// It is read-only and holds no plaintext state.
type PgResolver struct {
	pool   *pgxpool.Pool
	cipher Decrypter
}

// NewPgResolver builds a resolver over the shared pool and at-rest cipher. Both
// must be non-nil; a deployment without an encryption key cannot clone private
// repositories and should not construct a resolver.
func NewPgResolver(pool *pgxpool.Pool, cipher Decrypter) *PgResolver {
	return &PgResolver{pool: pool, cipher: cipher}
}

// Resolve parses token_ref, loads the encrypted token for the referenced project,
// and returns the decrypted PAT. The plaintext must not be logged.
func (r *PgResolver) Resolve(ctx context.Context, tokenRef string) (string, error) {
	projectID, err := ProjectIDFromRef(tokenRef)
	if err != nil {
		return "", err
	}

	var encrypted []byte
	err = r.pool.QueryRow(ctx,
		`SELECT encrypted_token FROM repository_connections WHERE project_id = $1`,
		projectID,
	).Scan(&encrypted)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("%w: %s", ErrNotFound, tokenRef)
	}
	if err != nil {
		return "", fmt.Errorf("credentials: load encrypted token: %w", err)
	}

	plaintext, err := r.cipher.Decrypt(encrypted)
	if err != nil {
		return "", fmt.Errorf("credentials: decrypt token: %w", err)
	}
	return string(plaintext), nil
}

// ProjectIDFromRef extracts the project_id from a well-formed token_ref. Exposed
// so callers (and tests) can validate a ref without a database.
func ProjectIDFromRef(tokenRef string) (string, error) {
	tokenRef = strings.TrimSpace(tokenRef)
	if !strings.HasPrefix(tokenRef, tokenRefPrefix) {
		return "", fmt.Errorf("%w: %q", ErrMalformedRef, tokenRef)
	}
	projectID := strings.TrimPrefix(tokenRef, tokenRefPrefix)
	if projectID == "" || strings.Contains(projectID, "/") {
		return "", fmt.Errorf("%w: %q", ErrMalformedRef, tokenRef)
	}
	return projectID, nil
}
