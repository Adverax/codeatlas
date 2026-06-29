package githost

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// GitHub is the GitHub adapter for the Provider port (ADR-0001). It fetches
// repository metadata from the GitHub REST API. It applies a bounded number of
// retries with exponential backoff + jitter on transient failures (timeouts and
// 5xx) and propagates context cancellation. The PAT is sent in the Authorization
// header and is never logged (NFR-005, EXT-001 resilience).
type GitHub struct {
	httpClient *http.Client
	apiBase    string
	maxRetries int
	baseDelay  time.Duration
}

// GitHubOption configures the GitHub adapter.
type GitHubOption func(*GitHub)

// WithBaseURL overrides the GitHub REST API base (used in tests).
func WithBaseURL(base string) GitHubOption {
	return func(g *GitHub) { g.apiBase = strings.TrimRight(base, "/") }
}

// WithHTTPClient overrides the HTTP client (e.g. to set a short timeout in tests).
func WithHTTPClient(c *http.Client) GitHubOption { return func(g *GitHub) { g.httpClient = c } }

// WithMaxRetries sets the number of retries after the first attempt.
func WithMaxRetries(n int) GitHubOption { return func(g *GitHub) { g.maxRetries = n } }

// WithBaseDelay sets the base backoff delay.
func WithBaseDelay(d time.Duration) GitHubOption { return func(g *GitHub) { g.baseDelay = d } }

// NewGitHub builds a GitHub adapter with production-safe defaults: a 5s connect/
// request timeout and two retries.
func NewGitHub(opts ...GitHubOption) *GitHub {
	g := &GitHub{
		httpClient: &http.Client{Timeout: 5 * time.Second},
		apiBase:    "https://api.github.com",
		maxRetries: 2,
		baseDelay:  50 * time.Millisecond,
	}
	for _, o := range opts {
		o(g)
	}
	return g
}

type ghRepo struct {
	DefaultBranch string `json:"default_branch"`
	Private       bool   `json:"private"`
	Language      string `json:"language"`
}

// ValidateRepository implements Provider.
func (g *GitHub) ValidateRepository(ctx context.Context, repoURL, token string) (RepoMetadata, error) {
	owner, repo, err := parseGitHubURL(repoURL)
	if err != nil {
		return RepoMetadata{}, err
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s", g.apiBase, owner, repo)

	for attempt := 0; ; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return RepoMetadata{}, ErrGitHostUnavailable
			case <-time.After(g.backoff(attempt)):
			}
		}
		meta, retryable, err := g.do(ctx, endpoint, token)
		if err == nil {
			return meta, nil
		}
		if !retryable || attempt >= g.maxRetries {
			return RepoMetadata{}, err
		}
	}
}

// do performs one request. It returns retryable=true for transport failures and
// 5xx responses so the caller may retry.
func (g *GitHub) do(ctx context.Context, endpoint, token string) (RepoMetadata, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return RepoMetadata{}, false, ErrInvalidRepositoryURL
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	if token != "" {
		// Token carried in the header only; never logged.
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := g.httpClient.Do(req)
	if err != nil {
		// Timeout / connection error -> unavailable, retryable (AC-003).
		return RepoMetadata{}, true, ErrGitHostUnavailable
	}
	defer func() { _ = resp.Body.Close() }()

	switch {
	case resp.StatusCode == http.StatusOK:
		var body ghRepo
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			return RepoMetadata{}, false, ErrGitHostUnavailable
		}
		var langs []string
		if body.Language != "" {
			langs = []string{body.Language}
		}
		return RepoMetadata{DefaultBranch: body.DefaultBranch, Private: body.Private, Languages: langs}, false, nil
	case resp.StatusCode == http.StatusNotFound,
		resp.StatusCode == http.StatusUnauthorized,
		resp.StatusCode == http.StatusForbidden:
		// 404/401/403: the repository is missing or the credential cannot reach it
		// (AC-002). Not retryable.
		return RepoMetadata{}, false, ErrRepositoryNotFound
	case resp.StatusCode >= 500:
		return RepoMetadata{}, true, ErrGitHostUnavailable
	default:
		return RepoMetadata{}, false, ErrGitHostUnavailable
	}
}

// backoff returns an exponential delay with full jitter for the given attempt.
func (g *GitHub) backoff(attempt int) time.Duration {
	base := g.baseDelay << uint(attempt-1) // 50ms, 100ms, 200ms, ...
	if base <= 0 {
		base = g.baseDelay
	}
	jitter := time.Duration(rand.Int63n(int64(base/2) + 1))
	return base + jitter
}

// parseGitHubURL extracts owner/repo from an HTTPS GitHub URL.
func parseGitHubURL(raw string) (owner, repo string, err error) {
	raw = strings.TrimSpace(raw)
	u, e := url.Parse(raw)
	if e != nil || u.Host == "" {
		return "", "", ErrInvalidRepositoryURL
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 2 {
		return "", "", ErrInvalidRepositoryURL
	}
	owner = parts[0]
	repo = strings.TrimSuffix(parts[1], ".git")
	if owner == "" || repo == "" {
		return "", "", ErrInvalidRepositoryURL
	}
	return owner, repo, nil
}
