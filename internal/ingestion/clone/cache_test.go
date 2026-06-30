package clone

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// stubCloner is a Cloner that materialises a file into a fresh workspace and counts
// how many times it was invoked (to prove cache hits skip the live clone). It
// resolves the requested spec.CommitHash when set (modelling a live clone fetching a
// specific commit) — and writes commit-specific content so a stale checkout would be
// detectable — otherwise it falls back to a fixed commit/content.
type stubCloner struct {
	calls   int
	commit  string
	content string
	err     error
}

func (s *stubCloner) Clone(_ context.Context, spec Spec) (Workspace, error) {
	s.calls++
	if s.err != nil {
		return Workspace{}, s.err
	}
	commit := s.commit
	if spec.CommitHash != "" {
		commit = spec.CommitHash
	}
	content := s.content
	if content == "" {
		content = "body-" + commit // commit-specific content: stale reuse is detectable
	}
	dir, err := os.MkdirTemp("", "stub-clone-")
	if err != nil {
		return Workspace{}, err
	}
	if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte(content), 0o644); err != nil {
		return Workspace{}, err
	}
	return Workspace{Dir: dir, CommitHash: commit}, nil
}

// TestCachingCloner_NilCacheIsPassThrough: with no cache (EXT-005 absent) the
// wrapper clones live every time and never errors — the optional dependency's
// absence is tolerated (CON-004).
func TestCachingCloner_NilCacheIsPassThrough(t *testing.T) {
	inner := &stubCloner{commit: "abc", content: "hello"}
	c := NewCachingCloner(inner, nil)

	for i := 0; i < 2; i++ {
		ws, err := c.Clone(context.Background(), Spec{RepositoryURL: "https://x/y.git"})
		if err != nil {
			t.Fatalf("Clone: %v", err)
		}
		t.Cleanup(func() { _ = ws.Cleanup() })
	}
	if inner.calls != 2 {
		t.Errorf("inner clone calls = %d, want 2 (no cache)", inner.calls)
	}
}

// TestCachingCloner_FSCacheHitSameCommitSkipsClone: the first clone populates the FS
// cache under its resolved commit; a second clone requesting the SAME commit restores
// from the cache WITHOUT calling the live cloner, and returns an equivalent checkout
// (same commit + content).
func TestCachingCloner_FSCacheHitSameCommitSkipsClone(t *testing.T) {
	cache := NewFSArchiveCache(t.TempDir())
	inner := &stubCloner{commit: "deadbeef", content: "cached-body"}
	c := NewCachingCloner(inner, cache)
	// Same target commit on both clones → commit-exact cache hit.
	spec := Spec{RepositoryURL: "https://x/y.git", Branch: "main", CommitHash: "deadbeef"}

	ws1, err := c.Clone(context.Background(), spec)
	if err != nil {
		t.Fatalf("first Clone: %v", err)
	}
	t.Cleanup(func() { _ = ws1.Cleanup() })

	ws2, err := c.Clone(context.Background(), spec)
	if err != nil {
		t.Fatalf("second Clone: %v", err)
	}
	t.Cleanup(func() { _ = ws2.Cleanup() })

	if inner.calls != 1 {
		t.Errorf("inner clone calls = %d, want 1 (second served from cache)", inner.calls)
	}
	if ws2.CommitHash != "deadbeef" {
		t.Errorf("restored commit = %q, want deadbeef", ws2.CommitHash)
	}
	body, err := os.ReadFile(filepath.Join(ws2.Dir, "file.txt"))
	if err != nil {
		t.Fatalf("read restored file: %v", err)
	}
	if string(body) != "cached-body" {
		t.Errorf("restored content = %q, want cached-body", body)
	}
}

// TestCachingCloner_FSCacheNewCommitMissesAndClonesLive: after the branch advances
// to a new commit, a cache keyed by the OLD commit must MISS — the cloner is invoked
// live and the FRESH commit's content is returned, never the stale cached checkout
// (FR-014 freshness). This is the regression guard for the (repo,branch)-only key.
func TestCachingCloner_FSCacheNewCommitMissesAndClonesLive(t *testing.T) {
	cache := NewFSArchiveCache(t.TempDir())
	// stub resolves the requested commit and writes commit-specific content.
	inner := &stubCloner{}
	c := NewCachingCloner(inner, cache)
	base := Spec{RepositoryURL: "https://x/y.git", Branch: "main"}

	// First reindex at commit c1: live clone, cached under c1.
	specOld := base
	specOld.CommitHash = "c1"
	ws1, err := c.Clone(context.Background(), specOld)
	if err != nil {
		t.Fatalf("first Clone: %v", err)
	}
	t.Cleanup(func() { _ = ws1.Cleanup() })

	// Branch advanced: reindex now targets commit c2. The c1 cache entry must NOT be
	// served — a live clone fetches c2.
	specNew := base
	specNew.CommitHash = "c2"
	ws2, err := c.Clone(context.Background(), specNew)
	if err != nil {
		t.Fatalf("second Clone: %v", err)
	}
	t.Cleanup(func() { _ = ws2.Cleanup() })

	if inner.calls != 2 {
		t.Errorf("inner clone calls = %d, want 2 (new commit must miss the cache)", inner.calls)
	}
	if ws2.CommitHash != "c2" {
		t.Errorf("second checkout commit = %q, want c2 (fresh, not stale c1)", ws2.CommitHash)
	}
	body, err := os.ReadFile(filepath.Join(ws2.Dir, "file.txt"))
	if err != nil {
		t.Fatalf("read checkout file: %v", err)
	}
	if string(body) != "body-c2" {
		t.Errorf("second checkout content = %q, want body-c2 (no stale content served)", body)
	}

	// And re-requesting c2 now hits the re-cached entry (the cache rolled forward).
	ws3, err := c.Clone(context.Background(), specNew)
	if err != nil {
		t.Fatalf("third Clone: %v", err)
	}
	t.Cleanup(func() { _ = ws3.Cleanup() })
	if inner.calls != 2 {
		t.Errorf("inner clone calls = %d, want 2 (c2 now served from cache)", inner.calls)
	}
}

// TestCachingCloner_CacheMissFallsBackToLiveClone: a cache that always misses still
// yields a successful clone via the inner cloner (graceful fallback).
func TestCachingCloner_CacheMissFallsBackToLiveClone(t *testing.T) {
	inner := &stubCloner{commit: "live", content: "live-body"}
	c := NewCachingCloner(inner, missCache{})

	ws, err := c.Clone(context.Background(), Spec{RepositoryURL: "https://x/y.git", CommitHash: "live"})
	if err != nil {
		t.Fatalf("Clone: %v", err)
	}
	t.Cleanup(func() { _ = ws.Cleanup() })
	if inner.calls != 1 {
		t.Errorf("inner clone calls = %d, want 1 (cache miss → live)", inner.calls)
	}
	if ws.CommitHash != "live" {
		t.Errorf("commit = %q, want live", ws.CommitHash)
	}
}

// TestCachingCloner_CacheErrorDoesNotBreakClone: a cache whose Restore errors is
// treated as a miss — the clone still succeeds (the cache is never a hard
// dependency).
func TestCachingCloner_CacheErrorDoesNotBreakClone(t *testing.T) {
	inner := &stubCloner{commit: "live", content: "x"}
	c := NewCachingCloner(inner, errCache{})

	ws, err := c.Clone(context.Background(), Spec{RepositoryURL: "https://x/y.git", CommitHash: "live"})
	if err != nil {
		t.Fatalf("Clone: %v", err)
	}
	t.Cleanup(func() { _ = ws.Cleanup() })
	if inner.calls != 1 {
		t.Errorf("inner clone calls = %d, want 1 (cache error → live)", inner.calls)
	}
}

// TestFSArchiveCache_ConcurrentSaveSameKeyIsAtomic: several workers caching the SAME
// repo@branch@commit concurrently must never corrupt the entry. A subsequent Restore
// returns a complete checkout (marker present, all files intact), proving Save
// publishes atomically (stage into a temp dir + os.Rename) rather than via a racy
// in-place RemoveAll + file-by-file copy. No staging directory is left behind.
func TestFSArchiveCache_ConcurrentSaveSameKeyIsAtomic(t *testing.T) {
	cache := NewFSArchiveCache(t.TempDir())
	key := ArchiveKey{RepositoryURL: "https://x/y.git", Branch: "main", CommitHash: "c1"}

	mkWorkspace := func(body string) Workspace {
		dir, err := os.MkdirTemp("", "ws-")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(dir, "pkg"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "pkg", "x.go"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return Workspace{Dir: dir, CommitHash: "c1"}
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		ws := mkWorkspace("body-c1")
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { _ = os.RemoveAll(ws.Dir) }()
			if err := cache.Save(context.Background(), key, ws); err != nil {
				t.Errorf("concurrent Save: %v", err)
			}
		}()
	}
	wg.Wait()

	// The published entry must be complete and restorable.
	restored, ok, err := cache.Restore(context.Background(), key, t.TempDir())
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if !ok {
		t.Fatal("Restore missed after concurrent Save (entry not published atomically)")
	}
	t.Cleanup(func() { _ = os.RemoveAll(restored.Dir) })
	body, err := os.ReadFile(filepath.Join(restored.Dir, "file.txt"))
	if err != nil {
		t.Fatalf("read restored file: %v", err)
	}
	if string(body) != "body-c1" {
		t.Errorf("restored content = %q, want body-c1", body)
	}
	if _, err := os.Stat(filepath.Join(restored.Dir, "pkg", "x.go")); err != nil {
		t.Errorf("restored nested file missing: %v", err)
	}

	// No leftover staging directories under the branch dir.
	entries, err := os.ReadDir(cache.branchDir(key))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), stagingPrefix) {
			t.Errorf("leftover staging dir: %s", e.Name())
		}
	}
}

type missCache struct{}

func (missCache) Restore(context.Context, ArchiveKey, string) (Workspace, bool, error) {
	return Workspace{}, false, nil
}
func (missCache) Save(context.Context, ArchiveKey, Workspace) error { return nil }

type errCache struct{}

func (errCache) Restore(context.Context, ArchiveKey, string) (Workspace, bool, error) {
	return Workspace{}, false, errors.New("cache down")
}
func (errCache) Save(context.Context, ArchiveKey, Workspace) error { return errors.New("cache down") }
