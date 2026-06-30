package clone

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// ArchiveCache is the OPTIONAL EXT-005 snapshot-archive cache (COMP-015). It caches
// a raw repository checkout keyed by (repository, ref) so an incremental reindex can
// skip a redundant network git-clone (ADR-0018 performance hint, NFR-001).
//
// It is NEVER authoritative for chunk content — PostgreSQL is (ADR-0018
// db_authoritative). The cache's absence is fully tolerated: a nil ArchiveCache, a
// miss, or any cache error all fall back to a live clone, so EXT-005 stays optional
// (CON-004). Implementations must be safe for concurrent use.
type ArchiveCache interface {
	// Restore materialises a cached checkout for key into a fresh directory under
	// destParent and returns it. found=false (with a nil error) is a cache miss; the
	// caller then performs a live clone. An error is treated like a miss by
	// CachingCloner (the cache must never break cloning).
	Restore(ctx context.Context, key ArchiveKey, destParent string) (Workspace, bool, error)
	// Save stores a freshly cloned checkout under key for future Restore calls. It is
	// best-effort: a Save error must not fail the clone.
	Save(ctx context.Context, key ArchiveKey, ws Workspace) error
}

// ArchiveKey identifies a cached checkout. The cache is COMMIT-EXACT: an entry is
// keyed by (RepositoryURL, Branch, CommitHash) and is served only when CommitHash
// matches the resolved target commit, so a reindex after a new push never reuses a
// stale (branch-advanced) checkout (FR-014 freshness). CommitHash is the resolved
// commit only — no credential/token is ever part of the key or the on-disk path.
type ArchiveKey struct {
	RepositoryURL string
	Branch        string
	CommitHash    string
}

// CachingCloner wraps a Cloner with an OPTIONAL ArchiveCache (EXT-005). When the
// cache is present it tries Restore first and falls back to the inner Cloner on a
// miss or error, then best-effort Saves the fresh checkout. When the cache is nil it
// is a transparent pass-through to the inner Cloner — so wiring is identical whether
// or not EXT-005 is configured.
type CachingCloner struct {
	inner Cloner
	cache ArchiveCache // nil => always clone live (EXT-005 absent)
}

// NewCachingCloner wraps inner with cache. A nil cache yields a pass-through cloner.
func NewCachingCloner(inner Cloner, cache ArchiveCache) *CachingCloner {
	return &CachingCloner{inner: inner, cache: cache}
}

// Clone returns a cached checkout ONLY when the cache holds the exact target commit
// (spec.CommitHash); otherwise it clones live and caches the result under the
// commit the live clone actually resolved. A commit-exact lookup is what keeps a
// reindex fresh: when the branch has advanced past the cached commit, the lookup
// misses and the new content is fetched live (never the stale checkout). When the
// target commit is unknown (spec.CommitHash == ""), the cache conservatively skips
// the lookup — it cannot prove freshness — and clones live, still caching the
// result under the resolved commit for a later commit-known reindex. Cache failures
// degrade gracefully to a live clone (the cache is a performance optimisation,
// never a hard dependency).
func (c *CachingCloner) Clone(ctx context.Context, spec Spec) (Workspace, error) {
	// Restore is attempted only for a known target commit: serving a (repo,branch)
	// hit without a commit match could return a stale checkout (FR-014).
	if c.cache != nil && spec.CommitHash != "" {
		key := ArchiveKey{RepositoryURL: spec.RepositoryURL, Branch: spec.Branch, CommitHash: spec.CommitHash}
		if ws, ok, err := c.cache.Restore(ctx, key, spec.TmpDirOr()); err == nil && ok {
			return ws, nil
		}
	}
	ws, err := c.inner.Clone(ctx, spec)
	if err != nil {
		return Workspace{}, err
	}
	if c.cache != nil && ws.CommitHash != "" {
		// Cache under the commit the live clone actually resolved (which may differ
		// from spec.CommitHash if the branch moved), so the next reindex at this
		// commit hits and any older commit is evicted. Token is never part of the key.
		key := ArchiveKey{RepositoryURL: spec.RepositoryURL, Branch: spec.Branch, CommitHash: ws.CommitHash}
		// Best-effort: a Save failure must not fail the clone.
		_ = c.cache.Save(ctx, key, ws)
	}
	return ws, nil
}

// TmpDirOr returns the parent directory new workspaces should be created under for a
// restore; "" means os.TempDir(). Spec has no explicit field today, so this is a
// stable seam for future configuration.
func (Spec) TmpDirOr() string { return "" }

// FSArchiveCache is a filesystem-backed ArchiveCache: a simple, infra-free EXT-005
// stand-in (and reference implementation) that copies checkouts under a cache root
// keyed by (repository, branch, COMMIT). The commit is part of the on-disk path, so
// a lookup for a commit the cache does not hold simply misses (a stale checkout is
// never served). A repository+branch holds at most one cached commit at a time:
// Save evicts any earlier commit for that branch. No token/credential is ever part
// of the path. It demonstrates the optional clone-cache role without requiring S3; a
// production deployment would back ArchiveCache with EXT-005 (S3-compatible object
// storage) instead.
type FSArchiveCache struct {
	root string
}

var _ ArchiveCache = (*FSArchiveCache)(nil)

// NewFSArchiveCache builds a cache rooted at root (created on demand).
func NewFSArchiveCache(root string) *FSArchiveCache { return &FSArchiveCache{root: root} }

// commitMarker is the file inside a cached entry holding the resolved commit hash so
// Restore can reconstruct the Workspace without a git call.
const commitMarker = ".codeatlas-commit"

// branchDir is the per-(repo,branch) parent that holds the single cached commit
// entry. Only the repository URL and branch (never a token) reach the path.
func (f *FSArchiveCache) branchDir(key ArchiveKey) string {
	return filepath.Join(f.root, sanitizeKey(key.RepositoryURL)+"@"+sanitizeKey(key.Branch))
}

// entryDir is the commit-exact checkout directory: branchDir/<commit>.
func (f *FSArchiveCache) entryDir(key ArchiveKey) string {
	return filepath.Join(f.branchDir(key), sanitizeKey(key.CommitHash))
}

// Restore copies the cached checkout for the EXACT key.CommitHash into a fresh temp
// dir under destParent. A request for a commit the cache does not hold (or an empty
// commit) is a miss — never a stale checkout for a different commit.
func (f *FSArchiveCache) Restore(_ context.Context, key ArchiveKey, destParent string) (Workspace, bool, error) {
	if key.CommitHash == "" {
		return Workspace{}, false, nil // no commit to match → miss (never serve stale)
	}
	src := f.entryDir(key)
	commitBytes, err := os.ReadFile(filepath.Join(src, commitMarker))
	if err != nil {
		if os.IsNotExist(err) {
			return Workspace{}, false, nil // miss: this commit is not cached
		}
		return Workspace{}, false, fmt.Errorf("clone/cache: read marker: %w", err)
	}
	// Defensive: the marker must match the requested commit (the path already
	// encodes it). A mismatch is treated as a miss so stale content is never served.
	if strings.TrimSpace(string(commitBytes)) != key.CommitHash {
		return Workspace{}, false, nil
	}
	dst, err := os.MkdirTemp(destParent, "codeatlas-cache-")
	if err != nil {
		return Workspace{}, false, fmt.Errorf("clone/cache: create restore dir: %w", err)
	}
	if err := copyTree(src, dst); err != nil {
		_ = os.RemoveAll(dst)
		return Workspace{}, false, fmt.Errorf("clone/cache: restore tree: %w", err)
	}
	_ = os.Remove(filepath.Join(dst, commitMarker))
	return Workspace{Dir: dst, CommitHash: key.CommitHash}, true, nil
}

// Save copies a checkout into the cache under its exact commit, evicting any earlier
// commit cached for the same (repository, branch) so the cache holds one checkout per
// branch. A Save with no commit is a no-op (an unkeyable checkout).
//
// It is concurrency-safe: the checkout is staged in a sibling temp directory (marker
// included) and atomically os.Rename'd into place. Rename is atomic on the same
// filesystem, so two workers caching the same repo@branch never expose a half-copied
// entry — a concurrent Restore either misses (no entry yet → live clone) or sees the
// complete one. "Miss on partial" remains a backstop: a Restore ignores any entry
// without a matching marker. Eviction of an older commit is best-effort.
func (f *FSArchiveCache) Save(_ context.Context, key ArchiveKey, ws Workspace) error {
	if ws.Dir == "" || key.CommitHash == "" {
		return nil
	}
	dst := f.entryDir(key)
	// Already published at this exact commit (e.g. a racing worker won): nothing to do.
	if markerMatches(dst, key.CommitHash) {
		f.evictOtherCommits(key)
		return nil
	}
	branchDir := f.branchDir(key)
	if err := os.MkdirAll(branchDir, 0o755); err != nil {
		return fmt.Errorf("clone/cache: create branch dir: %w", err)
	}
	// Stage into a sibling temp dir, write the marker LAST, then atomically rename the
	// whole directory (marker and all) into place.
	staging, err := os.MkdirTemp(branchDir, stagingPrefix)
	if err != nil {
		return fmt.Errorf("clone/cache: create staging dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(staging) }() // no-op once renamed away
	if err := copyTree(ws.Dir, staging); err != nil {
		return fmt.Errorf("clone/cache: save tree: %w", err)
	}
	if err := os.WriteFile(filepath.Join(staging, commitMarker), []byte(key.CommitHash), 0o644); err != nil {
		return fmt.Errorf("clone/cache: write marker: %w", err)
	}
	if err := os.Rename(staging, dst); err != nil {
		// dst already exists. If a concurrent worker fully published this commit, accept
		// it; otherwise it is a stale/partial dir — clear it and republish atomically.
		if markerMatches(dst, key.CommitHash) {
			f.evictOtherCommits(key)
			return nil
		}
		if rmErr := os.RemoveAll(dst); rmErr != nil {
			return fmt.Errorf("clone/cache: clear stale entry: %w", rmErr)
		}
		if err := os.Rename(staging, dst); err != nil {
			return fmt.Errorf("clone/cache: publish entry: %w", err)
		}
	}
	// Best-effort eviction of any OLDER commit for this branch (bounded: one cached
	// commit per branch). Done AFTER publishing so a Restore is never left without an
	// entry; a failure just leaves an extra entry a later Save will clear.
	f.evictOtherCommits(key)
	return nil
}

// stagingPrefix names the in-flight staging directories of concurrent Save writers so
// evictOtherCommits can skip them.
const stagingPrefix = ".staging-"

// markerMatches reports whether dir holds a commit marker equal to commit (i.e. a
// fully published, non-stale cache entry for that commit).
func markerMatches(dir, commit string) bool {
	b, err := os.ReadFile(filepath.Join(dir, commitMarker))
	return err == nil && strings.TrimSpace(string(b)) == commit
}

// evictOtherCommits removes any cached commit entries for this branch OTHER than the
// one just published (the cache holds one commit per branch). It is best-effort: a
// failure leaves an extra entry that a later Save clears, never breaking correctness,
// and it never touches a concurrent writer's in-flight staging directory.
func (f *FSArchiveCache) evictOtherCommits(key ArchiveKey) {
	branchDir := f.branchDir(key)
	keep := sanitizeKey(key.CommitHash)
	entries, err := os.ReadDir(branchDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() || e.Name() == keep || strings.HasPrefix(e.Name(), stagingPrefix) {
			continue
		}
		_ = os.RemoveAll(filepath.Join(branchDir, e.Name()))
	}
}

// sanitizeKey makes a repository URL / branch safe for use as a single path segment.
func sanitizeKey(s string) string {
	repl := func(r rune) rune {
		switch r {
		case '/', '\\', ':', '@', ' ', '?', '#':
			return '_'
		default:
			return r
		}
	}
	return strings.Map(repl, s)
}

// copyTree recursively copies the regular files and directories of src into dst.
func copyTree(src, dst string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		switch {
		case info.IsDir():
			return os.MkdirAll(target, 0o755)
		case info.Mode().IsRegular():
			return copyFile(path, target, info.Mode().Perm())
		default:
			return nil // skip symlinks/devices: a checkout cache holds regular files
		}
	})
}

func copyFile(src, dst string, perm os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
