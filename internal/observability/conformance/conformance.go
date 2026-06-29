// Package conformance implements the Architecture Conformance Monitor (COMP-032)
// of the CTX-006 Platform Observability context.
//
// It is a dependency-free, stdlib-only import-guard (go/parser) enforcing NFR-007
// (AC-083): no package belonging to one bounded context may directly import the
// internal packages of another bounded context. The only permitted cross-context
// targets are the shared foundation (internal/platform — the shared kernel) and
// the observability library itself (internal/observability — the explicit
// ADR-0009 carve-out). The check is consumed both by
// TestArchitecture_NoCrossContextDirectImports and by cmd/archcheck so it can run
// in CI without infrastructure.
package conformance

import (
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// SharedContexts are the directory roots under internal/ that any bounded context
// may import. internal/platform is the shared kernel; internal/observability is
// the ADR-0009 shared-library carve-out from the NFR-007 import-guard rule.
var SharedContexts = map[string]bool{
	"platform":      true,
	"observability": true,
}

// Violation is a single illegal cross-context import.
type Violation struct {
	// File is the path (relative to the repo root) of the offending source file.
	File string
	// FromContext is the bounded context the file belongs to.
	FromContext string
	// ToContext is the bounded context being illegally imported.
	ToContext string
	// Import is the full offending import path.
	Import string
}

func (v Violation) String() string {
	return fmt.Sprintf("%s: context %q imports context %q (%s)", v.File, v.FromContext, v.ToContext, v.Import)
}

// Check scans every non-test .go file under <root>/internal and returns all
// cross-context import violations. modulePath is the Go module path (e.g.
// github.com/adverax/codeatlas) used to recognise first-party imports. The
// returned violations are sorted for deterministic output.
func Check(root, modulePath string) ([]Violation, error) {
	internalRoot := filepath.Join(root, "internal")
	internalPrefix := modulePath + "/internal/"

	var violations []Violation
	fset := token.NewFileSet()

	walkErr := filepath.WalkDir(internalRoot, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		fromCtx := contextOf(filepath.ToSlash(rel))
		if fromCtx == "" {
			return nil
		}

		f, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			return fmt.Errorf("parse %s: %w", rel, err)
		}
		for _, spec := range f.Imports {
			imp, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				continue
			}
			if !strings.HasPrefix(imp, internalPrefix) {
				continue
			}
			toCtx := firstSegment(strings.TrimPrefix(imp, internalPrefix))
			if toCtx == "" || toCtx == fromCtx || SharedContexts[toCtx] {
				continue
			}
			violations = append(violations, Violation{
				File:        filepath.ToSlash(rel),
				FromContext: fromCtx,
				ToContext:   toCtx,
				Import:      imp,
			})
		}
		return nil
	})
	if walkErr != nil {
		return nil, walkErr
	}

	sort.Slice(violations, func(i, j int) bool {
		if violations[i].File != violations[j].File {
			return violations[i].File < violations[j].File
		}
		return violations[i].Import < violations[j].Import
	})
	return violations, nil
}

// contextOf returns the bounded-context segment of a repo-relative file path of
// the form "internal/<context>/...". It returns "" for files directly under
// internal/ (no owning context).
func contextOf(relPath string) string {
	const prefix = "internal/"
	if !strings.HasPrefix(relPath, prefix) {
		return ""
	}
	rest := strings.TrimPrefix(relPath, prefix)
	if !strings.Contains(rest, "/") {
		// A file directly under internal/ has no owning context.
		return ""
	}
	return firstSegment(rest)
}

func firstSegment(p string) string {
	if i := strings.IndexByte(p, '/'); i >= 0 {
		return p[:i]
	}
	return p
}

// FindModulePath reads the module path from go.mod at root.
func FindModulePath(root string) (string, error) {
	data, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		return "", fmt.Errorf("read go.mod: %w", err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "module ") {
			return strings.TrimSpace(strings.TrimPrefix(line, "module ")), nil
		}
	}
	return "", fmt.Errorf("module directive not found in %s/go.mod", root)
}

// FindRepoRoot walks up from start until it finds a directory containing go.mod.
func FindRepoRoot(start string) (string, error) {
	dir := start
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("go.mod not found walking up from %s", start)
		}
		dir = parent
	}
}
