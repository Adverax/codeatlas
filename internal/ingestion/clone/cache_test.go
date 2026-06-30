package clone

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// stubCloner is a Cloner that materialises a fixed file into a fresh workspace and
// counts how many times it was invoked (to prove cache hits skip the live clone).
type stubCloner struct {
	calls   int
	commit  string
	content string
	err     error
}

func (s *stubCloner) Clone(_ context.Context, _ Spec) (Workspace, error) {
	s.calls++
	if s.err != nil {
		return Workspace{}, s.err
	}
	dir, err := os.MkdirTemp("", "stub-clone-")
	if err != nil {
		return Workspace{}, err
	}
	if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte(s.content), 0o644); err != nil {
		return Workspace{}, err
	}
	return Workspace{Dir: dir, CommitHash: s.commit}, nil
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

// TestCachingCloner_FSCacheHitSkipsClone: the first clone populates the FS cache;
// the second restores from it WITHOUT calling the live cloner, and returns an
// equivalent checkout (same commit + content).
func TestCachingCloner_FSCacheHitSkipsClone(t *testing.T) {
	cache := NewFSArchiveCache(t.TempDir())
	inner := &stubCloner{commit: "deadbeef", content: "cached-body"}
	c := NewCachingCloner(inner, cache)
	spec := Spec{RepositoryURL: "https://x/y.git", Branch: "main"}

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

// TestCachingCloner_CacheMissFallsBackToLiveClone: a cache that always misses still
// yields a successful clone via the inner cloner (graceful fallback).
func TestCachingCloner_CacheMissFallsBackToLiveClone(t *testing.T) {
	inner := &stubCloner{commit: "live", content: "live-body"}
	c := NewCachingCloner(inner, missCache{})

	ws, err := c.Clone(context.Background(), Spec{RepositoryURL: "https://x/y.git"})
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

	ws, err := c.Clone(context.Background(), Spec{RepositoryURL: "https://x/y.git"})
	if err != nil {
		t.Fatalf("Clone: %v", err)
	}
	t.Cleanup(func() { _ = ws.Cleanup() })
	if inner.calls != 1 {
		t.Errorf("inner clone calls = %d, want 1 (cache error → live)", inner.calls)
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
