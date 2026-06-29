package conformance

import (
	"os"
	"path/filepath"
	"testing"
)

// TestArchitecture_NoCrossContextDirectImports covers AC-083: the real codebase
// must contain zero cross-context direct imports.
func TestArchitecture_NoCrossContextDirectImports(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	root, err := FindRepoRoot(wd)
	if err != nil {
		t.Fatalf("find repo root: %v", err)
	}
	modulePath, err := FindModulePath(root)
	if err != nil {
		t.Fatalf("find module path: %v", err)
	}

	violations, err := Check(root, modulePath)
	if err != nil {
		t.Fatalf("conformance check: %v", err)
	}
	if len(violations) > 0 {
		for _, v := range violations {
			t.Errorf("cross-context import violation: %s", v)
		}
	}
}

// writeTree materialises a synthetic repo (go.mod + the given files) under a temp
// dir and returns its root.
func writeTree(t *testing.T, module string, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	all := map[string]string{"go.mod": "module " + module + "\n\ngo 1.25\n"}
	for k, v := range files {
		all[k] = v
	}
	for rel, content := range all {
		full := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// TestConformance_DetectsSyntheticCrossImport proves the guard fails on a known
// violation: context "alpha" importing context "beta"'s internal package.
func TestConformance_DetectsSyntheticCrossImport(t *testing.T) {
	const mod = "example.com/app"
	root := writeTree(t, mod, map[string]string{
		"internal/alpha/svc.go": `package alpha

import _ "example.com/app/internal/beta/store"

func F() {}
`,
		"internal/beta/store/store.go": `package store

func G() {}
`,
	})

	violations, err := Check(root, mod)
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	if len(violations) != 1 {
		t.Fatalf("got %d violations, want 1: %+v", len(violations), violations)
	}
	v := violations[0]
	if v.FromContext != "alpha" || v.ToContext != "beta" {
		t.Errorf("violation = %+v, want alpha -> beta", v)
	}
}

// TestConformance_AllowsSharedLibraryImport proves the ADR-0009 carve-out: a
// context may import internal/platform (shared kernel) and internal/observability
// (shared observability library) without violation.
func TestConformance_AllowsSharedLibraryImport(t *testing.T) {
	const mod = "example.com/app"
	root := writeTree(t, mod, map[string]string{
		"internal/alpha/svc.go": `package alpha

import (
	_ "example.com/app/internal/platform/config"
	_ "example.com/app/internal/observability/collector"
	_ "example.com/app/internal/alpha/sub"
)

func F() {}
`,
		"internal/alpha/sub/sub.go":             "package sub\n",
		"internal/platform/config/config.go":    "package config\n",
		"internal/observability/collector/c.go": "package collector\n",
	})

	violations, err := Check(root, mod)
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	if len(violations) != 0 {
		t.Errorf("expected no violations, got: %+v", violations)
	}
}

// TestConformance_IgnoresTestFiles confirms _test.go files are not scanned (the
// guard governs production imports only).
func TestConformance_IgnoresTestFiles(t *testing.T) {
	const mod = "example.com/app"
	root := writeTree(t, mod, map[string]string{
		"internal/alpha/svc_test.go": `package alpha

import _ "example.com/app/internal/beta/store"
`,
		"internal/beta/store/store.go": "package store\n",
	})

	violations, err := Check(root, mod)
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	if len(violations) != 0 {
		t.Errorf("test files must be ignored, got: %+v", violations)
	}
}
