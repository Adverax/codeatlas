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

// ArchiveKey identifies a cached checkout. CommitHash, when known, makes the cache
// commit-exact; otherwise (RepositoryURL, Branch) keys the latest cached checkout
// of that ref.
type ArchiveKey struct {
	RepositoryURL string
	Branch        string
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

// Clone returns a cached checkout when available, otherwise clones live and caches
// the result. Cache failures degrade gracefully to a live clone (the cache is a
// performance optimisation, never a hard dependency).
func (c *CachingCloner) Clone(ctx context.Context, spec Spec) (Workspace, error) {
	if c.cache != nil {
		key := ArchiveKey{RepositoryURL: spec.RepositoryURL, Branch: spec.Branch}
		if ws, ok, err := c.cache.Restore(ctx, key, spec.TmpDirOr()); err == nil && ok {
			return ws, nil
		}
	}
	ws, err := c.inner.Clone(ctx, spec)
	if err != nil {
		return Workspace{}, err
	}
	if c.cache != nil {
		key := ArchiveKey{RepositoryURL: spec.RepositoryURL, Branch: spec.Branch}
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
// keyed by repository+branch. It demonstrates the optional clone-cache role without
// requiring S3; a production deployment would back ArchiveCache with EXT-005
// (S3-compatible object storage) instead.
type FSArchiveCache struct {
	root string
}

var _ ArchiveCache = (*FSArchiveCache)(nil)

// NewFSArchiveCache builds a cache rooted at root (created on demand).
func NewFSArchiveCache(root string) *FSArchiveCache { return &FSArchiveCache{root: root} }

// commitMarker is the file inside a cached entry holding the resolved commit hash so
// Restore can reconstruct the Workspace without a git call.
const commitMarker = ".codeatlas-commit"

func (f *FSArchiveCache) entryDir(key ArchiveKey) string {
	return filepath.Join(f.root, sanitizeKey(key.RepositoryURL)+"@"+sanitizeKey(key.Branch))
}

// Restore copies a cached checkout into a fresh temp dir under destParent.
func (f *FSArchiveCache) Restore(_ context.Context, key ArchiveKey, destParent string) (Workspace, bool, error) {
	src := f.entryDir(key)
	commitBytes, err := os.ReadFile(filepath.Join(src, commitMarker))
	if err != nil {
		if os.IsNotExist(err) {
			return Workspace{}, false, nil // miss
		}
		return Workspace{}, false, fmt.Errorf("clone/cache: read marker: %w", err)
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
	return Workspace{Dir: dst, CommitHash: strings.TrimSpace(string(commitBytes))}, true, nil
}

// Save copies a checkout into the cache, replacing any prior entry for the key.
func (f *FSArchiveCache) Save(_ context.Context, key ArchiveKey, ws Workspace) error {
	if ws.Dir == "" {
		return nil
	}
	dst := f.entryDir(key)
	if err := os.RemoveAll(dst); err != nil {
		return fmt.Errorf("clone/cache: clear entry: %w", err)
	}
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return fmt.Errorf("clone/cache: create entry: %w", err)
	}
	if err := copyTree(ws.Dir, dst); err != nil {
		return fmt.Errorf("clone/cache: save tree: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dst, commitMarker), []byte(ws.CommitHash), 0o644); err != nil {
		return fmt.Errorf("clone/cache: write marker: %w", err)
	}
	return nil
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
