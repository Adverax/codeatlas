// Package clone implements the Repository Cloner / Git ACL (COMP-009) of CTX-002.
//
// It performs READ-ONLY clones of a target repository over HTTPS into a temporary
// workspace, using a credential resolved from the platform credential seam. The
// token is supplied OUT OF BAND via the child git process's ENVIRONMENT
// (GIT_CONFIG_COUNT/KEY/VALUE carrying an http.extraHeader AUTHORIZATION header,
// NFR-005): it is never embedded in the clone URL or remote, never written to the
// workspace's .git/config, and — crucially — never placed on the command line, so
// it appears neither on disk nor in world-readable /proc/<pid>/cmdline / ps. A PAT
// therefore never lands anywhere a co-tenant process can read it. This is CTX-002's
// own git access, distinct from CTX-001's metadata ACL —
// the two contexts do not share git code (NFR-007). The Git ACL is enforced by
// construction: only `clone` (a read operation) is ever invoked; nothing here
// pushes or writes back to the remote.
//
// Resilience: every git invocation runs under a context deadline, and transient
// failures are retried with exponential backoff + jitter (a clone is idempotent —
// the workspace is recreated each attempt).
package clone

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"math/rand"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"
)

// Spec describes what to clone.
type Spec struct {
	// RepositoryURL is the HTTPS URL of the repository.
	RepositoryURL string
	// Branch is the ref to check out; "" clones the remote's default branch.
	Branch string
	// Token is the decrypted access credential (resolved via the platform
	// credential seam). It is injected into the clone URL and never logged. "" is
	// permitted for a public repository.
	Token string
	// CommitHash is the TARGET commit the job wants indexed, when known ahead of
	// the clone (the trigger carried it). It is used ONLY to make the optional
	// EXT-005 clone cache commit-exact: a cached checkout is served only when its
	// recorded commit matches this value, so a stale (branch-advanced) checkout is
	// never reused (FR-014 freshness). "" means the target commit is unknown, in
	// which case the cache conservatively skips the lookup and clones live. It is
	// NOT a secret and is never part of any credential.
	CommitHash string
}

// Workspace is a cloned checkout on local disk. The caller must Cleanup it.
type Workspace struct {
	// Dir is the absolute path of the checkout.
	Dir string
	// CommitHash is the resolved HEAD commit of the checkout.
	CommitHash string
}

// Cleanup removes the workspace directory. Safe to call on a zero Workspace.
func (w Workspace) Cleanup() error {
	if w.Dir == "" {
		return nil
	}
	return os.RemoveAll(w.Dir)
}

// Cloner clones repositories. The git adapter is the production implementation;
// the orchestrator depends on this interface so tests can supply a fake without a
// real git binary or network.
type Cloner interface {
	Clone(ctx context.Context, spec Spec) (Workspace, error)
}

// Options tune the git cloner.
type Options struct {
	// Timeout bounds a single clone attempt. Must be > 0.
	Timeout time.Duration
	// MaxAttempts is the total number of clone attempts (≥1).
	MaxAttempts int
	// BaseBackoff is the first retry delay; it grows exponentially with jitter.
	BaseBackoff time.Duration
	// TmpDir is the parent directory for workspaces ("" → os.TempDir()).
	TmpDir string
}

func (o Options) withDefaults() Options {
	if o.Timeout <= 0 {
		o.Timeout = 5 * time.Minute
	}
	if o.MaxAttempts <= 0 {
		o.MaxAttempts = 3
	}
	if o.BaseBackoff <= 0 {
		o.BaseBackoff = 500 * time.Millisecond
	}
	return o
}

// GitCloner is the git-CLI-backed Cloner.
type GitCloner struct {
	opts Options
	rand *rand.Rand
}

// NewGitCloner builds a git cloner with the given options.
func NewGitCloner(opts Options) *GitCloner {
	return &GitCloner{
		opts: opts.withDefaults(),
		rand: rand.New(rand.NewSource(time.Now().UnixNano())),
	}
}

// Clone shallow-clones spec into a fresh temp workspace and resolves HEAD. It
// retries transient failures with backoff+jitter, aborting immediately on
// context cancellation. The token is supplied to the git process out of band (an
// http.extraHeader passed through the child process environment, never argv) and
// never appears in the workspace on disk, in the process command line, nor in
// returned errors.
func (g *GitCloner) Clone(ctx context.Context, spec Spec) (Workspace, error) {
	if err := validateRepoURL(spec.RepositoryURL); err != nil {
		return Workspace{}, err
	}

	var lastErr error
	for attempt := 1; attempt <= g.opts.MaxAttempts; attempt++ {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return Workspace{}, ctxErr
		}
		ws, attemptErr := g.attempt(ctx, spec.RepositoryURL, spec.Branch, spec.Token)
		if attemptErr == nil {
			return ws, nil
		}
		lastErr = attemptErr
		if attempt < g.opts.MaxAttempts {
			if waitErr := g.backoff(ctx, attempt); waitErr != nil {
				return Workspace{}, waitErr
			}
		}
	}
	// lastErr is already redacted (attempt() redacts the token + auth header
	// before wrapping), so no credential reaches a returned error.
	return Workspace{}, fmt.Errorf("clone: exhausted %d attempts: %w", g.opts.MaxAttempts, lastErr)
}

func (g *GitCloner) attempt(ctx context.Context, repoURL, branch, token string) (Workspace, error) {
	dir, err := os.MkdirTemp(g.opts.TmpDir, "codeatlas-clone-")
	if err != nil {
		return Workspace{}, fmt.Errorf("clone: create workspace: %w", err)
	}

	cctx, cancel := context.WithTimeout(ctx, g.opts.Timeout)
	defer cancel()

	// The credential travels via authEnv (child process environment), NOT argv:
	// nothing secret reaches the command line, so /proc/<pid>/cmdline and `ps`
	// never expose the PAT. A top-level GIT_CONFIG_* http.extraHeader is also not
	// written to the cloned repo's .git/config, so it never persists on disk.
	if err := runGit(cctx, "", "git clone", authEnv(token), cloneArgs(repoURL, branch, dir)...); err != nil {
		_ = os.RemoveAll(dir)
		return Workspace{}, redact(err, token)
	}

	commit, err := headCommit(cctx, dir)
	if err != nil {
		_ = os.RemoveAll(dir)
		return Workspace{}, err
	}
	return Workspace{Dir: dir, CommitHash: commit}, nil
}

// cloneArgs builds the git clone argv. It deliberately carries NO credential: the
// auth header travels via authEnv (the child environment), so the token can never
// appear on the command line.
func cloneArgs(repoURL, branch, dir string) []string {
	args := []string{"clone", "--depth", "1", "--single-branch"}
	if branch != "" {
		args = append(args, "--branch", branch)
	}
	return append(args, repoURL, dir)
}

func (g *GitCloner) backoff(ctx context.Context, attempt int) error {
	// Exponential backoff with full jitter.
	base := g.opts.BaseBackoff << (attempt - 1)
	delay := time.Duration(g.rand.Int63n(int64(base) + 1))
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func headCommit(ctx context.Context, dir string) (string, error) {
	out, err := output(ctx, dir, "git rev-parse", "rev-parse", "HEAD")
	if err != nil {
		return "", fmt.Errorf("clone: resolve HEAD: %w", err)
	}
	return strings.TrimSpace(out), nil
}

// runGit runs git with the given args, labelling wrapped errors with label (the
// human-readable operation, e.g. "git clone") rather than args[0] — which would
// otherwise read "git: …" now that no credential flag prefixes the subcommand.
// extraEnv carries per-invocation config (e.g. the auth header from authEnv) via
// the child environment so it never appears on the command line.
func runGit(ctx context.Context, dir, label string, extraEnv []string, args ...string) error {
	cmd := exec.CommandContext(ctx, "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(gitEnv(), extraEnv...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %w: %s", label, err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func output(ctx context.Context, dir, label string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = gitEnv()
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("%s: %w", label, err)
	}
	return string(out), nil
}

// gitEnv disables interactive credential prompts so a bad/expired token fails
// fast instead of hanging the worker.
func gitEnv() []string {
	return append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ASKPASS=true",
		"GCM_INTERACTIVE=never",
	)
}

// authEnv returns the per-process git config env that carries the credential as an
// http.extraHeader WITHOUT placing it on the command line. Per-pid environment is
// not world-readable (unlike /proc/<pid>/cmdline), and a top-level GIT_CONFIG_*
// value is not written to the cloned repo's .git/config, so the PAT lands neither
// in argv nor on disk (NFR-005). Returns nil for an empty token (public repo).
func authEnv(token string) []string {
	if token == "" {
		return nil
	}
	auth := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
	return []string{
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=http.extraHeader",
		"GIT_CONFIG_VALUE_0=AUTHORIZATION: basic " + auth,
	}
}

// validateRepoURL requires an https clone URL: a token (carried in the
// AUTHORIZATION header) must never travel over plaintext http.
func validateRepoURL(repoURL string) error {
	u, err := url.Parse(repoURL)
	if err != nil {
		return fmt.Errorf("clone: parse repository url: %w", err)
	}
	if u.Scheme != "https" {
		return fmt.Errorf("clone: repository url must be https, got %q", u.Scheme)
	}
	return nil
}

// redact strips the credential out of an error so it can never leak into a log
// line (NFR-005). It removes BOTH the bare token and its base64 AUTHORIZATION
// form, so neither a git echo of the -c value nor a re-encoded header can leak it.
func redact(err error, token string) error {
	if token == "" {
		return err
	}
	msg := err.Error()
	auth := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
	msg = strings.ReplaceAll(msg, auth, "REDACTED")
	msg = strings.ReplaceAll(msg, token, "REDACTED")
	return errors.New(msg)
}
