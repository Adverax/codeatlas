// Package clone implements the Repository Cloner / Git ACL (COMP-009) of CTX-002.
//
// It performs READ-ONLY clones of a target repository over HTTPS into a temporary
// workspace, using a credential resolved from the platform credential seam (the
// token is injected into the clone URL and never logged). This is CTX-002's own
// git access, distinct from CTX-001's metadata ACL — the two contexts do not
// share git code (NFR-007). The Git ACL is enforced by construction: only `clone`
// (a read operation) is ever invoked; nothing here pushes or writes back to the
// remote.
//
// Resilience: every git invocation runs under a context deadline, and transient
// failures are retried with exponential backoff + jitter (a clone is idempotent —
// the workspace is recreated each attempt).
package clone

import (
	"context"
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
// context cancellation. The token is injected into the URL for the git process
// only and never appears in returned errors.
func (g *GitCloner) Clone(ctx context.Context, spec Spec) (Workspace, error) {
	cloneURL, err := injectToken(spec.RepositoryURL, spec.Token)
	if err != nil {
		return Workspace{}, err
	}

	var lastErr error
	for attempt := 1; attempt <= g.opts.MaxAttempts; attempt++ {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return Workspace{}, ctxErr
		}
		ws, attemptErr := g.attempt(ctx, cloneURL, spec.Branch)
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
	// lastErr is already redacted (git errors include the *file* URL we pass, not
	// the token, because attempt() redacts before wrapping).
	return Workspace{}, fmt.Errorf("clone: exhausted %d attempts: %w", g.opts.MaxAttempts, lastErr)
}

func (g *GitCloner) attempt(ctx context.Context, cloneURL, branch string) (Workspace, error) {
	dir, err := os.MkdirTemp(g.opts.TmpDir, "codeatlas-clone-")
	if err != nil {
		return Workspace{}, fmt.Errorf("clone: create workspace: %w", err)
	}

	cctx, cancel := context.WithTimeout(ctx, g.opts.Timeout)
	defer cancel()

	args := []string{"clone", "--depth", "1", "--single-branch"}
	if branch != "" {
		args = append(args, "--branch", branch)
	}
	args = append(args, cloneURL, dir)

	if err := runGit(cctx, "", args...); err != nil {
		_ = os.RemoveAll(dir)
		return Workspace{}, redact(err, cloneURL)
	}

	commit, err := headCommit(cctx, dir)
	if err != nil {
		_ = os.RemoveAll(dir)
		return Workspace{}, err
	}
	return Workspace{Dir: dir, CommitHash: commit}, nil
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
	out, err := output(ctx, dir, "rev-parse", "HEAD")
	if err != nil {
		return "", fmt.Errorf("clone: resolve HEAD: %w", err)
	}
	return strings.TrimSpace(out), nil
}

func runGit(ctx context.Context, dir string, args ...string) error {
	cmd := exec.CommandContext(ctx, "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = gitEnv()
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func output(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = gitEnv()
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w", args[0], err)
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

// injectToken embeds the token as the userinfo of an HTTPS URL. Only https is
// permitted (a token must never travel over plaintext http).
func injectToken(repoURL, token string) (string, error) {
	u, err := url.Parse(repoURL)
	if err != nil {
		return "", fmt.Errorf("clone: parse repository url: %w", err)
	}
	if u.Scheme != "https" {
		return "", fmt.Errorf("clone: repository url must be https, got %q", u.Scheme)
	}
	if token != "" {
		// x-access-token is accepted by GitHub/GitLab/Bitbucket for PAT auth.
		u.User = url.UserPassword("x-access-token", token)
	}
	return u.String(), nil
}

// redact strips the token-bearing clone URL out of an error so a credential can
// never leak into a log line (NFR-005).
func redact(err error, cloneURL string) error {
	msg := err.Error()
	if u, perr := url.Parse(cloneURL); perr == nil && u.User != nil {
		u.User = url.User("x-access-token")
		safe := u.String()
		msg = strings.ReplaceAll(msg, cloneURL, safe)
	}
	return errors.New(msg)
}
