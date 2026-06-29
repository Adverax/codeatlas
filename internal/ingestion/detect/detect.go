// Package detect implements the Structure Detector & Exclusion Filter (COMP-010)
// of CTX-002.
//
// It walks a cloned repository tree and classifies each file as a candidate for
// indexing or a skip. Skips are produced for: project exclusion rules
// (node_modules, vendor, .git, build artifacts, *.min.js, ...), binary files,
// empty files, and generated files. Each skip carries a reason matching the
// EVT-008 skip_reason vocabulary (excluded|binary|generated|empty). Language
// detection by extension annotates candidates for the downstream parser.
//
// The exclusion-rule semantics (glob patterns, "!" re-include, last-match-wins,
// directory-prefix match) mirror CTX-001's published rules but are re-implemented
// here: a bounded context must not import another context's packages (NFR-007).
package detect

import (
	"bytes"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Skip reason vocabulary (EVT-008 skip_reason).
const (
	ReasonExcluded  = "excluded"
	ReasonBinary    = "binary"
	ReasonGenerated = "generated"
	ReasonEmpty     = "empty"
)

// DefaultExclusions are applied when a project supplies no rules. vendor/ is
// excluded by default and can be re-enabled per project with a "!vendor/" rule.
func DefaultExclusions() []string {
	return []string{
		".git/",
		"node_modules/",
		"vendor/",
		"dist/",
		"build/",
		"target/",
		"*.min.js",
		"*.min.css",
	}
}

// coreExclusions is the HARD, non-overridable exclusion set always unioned with
// project rules: project rules (including a "!" re-include) can never drop these.
// .git/ must never be walked — it carries git internals and is never source to
// index — so a project rule set that omits it (or tries "!.git/") cannot expose
// it. Binary/.env/certificate content is guarded independently and always-on by
// IsBinary detection and the secret scanner's path/content gate (which run on
// candidates regardless of project rules), so those are intentionally NOT listed
// here: excluding them at the walk would suppress the SecretDetected signal.
func coreExclusions() []string {
	return []string{".git/"}
}

// Candidate is a file selected for ProcessFile.
type Candidate struct {
	// Path is the repository-relative slash path.
	Path string
	// AbsPath is the absolute path on disk in the clone workspace.
	AbsPath string
	// Language is the detected language label (e.g. "go", "python"), or "" when
	// unknown.
	Language string
	// Size is the file size in bytes.
	Size int64
}

// Skipped records one excluded file and why (EVT-008).
type Skipped struct {
	Path   string
	Reason string
}

// Result is the outcome of walking a tree.
type Result struct {
	Candidates []Candidate
	Skipped    []Skipped
}

// Detector walks a tree applying exclusion rules and binary/empty/generated
// detection. It is safe for concurrent use.
type Detector struct {
	core  []string
	rules []string
}

// New builds a Detector. When rules is empty, DefaultExclusions are used. The
// hard coreExclusions are ALWAYS unioned and applied first, so a project rule set
// (even one with a "!" re-include) can never drop a core path such as .git/.
func New(rules []string) *Detector {
	if len(rules) == 0 {
		rules = DefaultExclusions()
	}
	return &Detector{core: coreExclusions(), rules: rules}
}

// Walk traverses root and classifies every regular file. Directory exclusions
// prune the walk early (a matched directory's subtree is not descended). It
// returns an error only for an unreadable tree; a per-file read error degrades to
// a skip so one bad file never aborts detection.
func (d *Detector) Walk(root string) (Result, error) {
	var res Result
	walkErr := filepath.WalkDir(root, func(absPath string, entry fs.DirEntry, err error) error {
		if err != nil {
			// Unreadable directory entry: skip its subtree but keep walking.
			if entry != nil && entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel, relErr := filepath.Rel(root, absPath)
		if relErr != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if rel == "." {
			return nil
		}

		if entry.IsDir() {
			if d.excluded(rel + "/") {
				return filepath.SkipDir
			}
			return nil
		}
		if !entry.Type().IsRegular() {
			return nil // symlinks, sockets, devices are ignored
		}

		if d.excluded(rel) {
			res.Skipped = append(res.Skipped, Skipped{Path: rel, Reason: ReasonExcluded})
			return nil
		}

		info, infoErr := entry.Info()
		if infoErr != nil {
			res.Skipped = append(res.Skipped, Skipped{Path: rel, Reason: ReasonExcluded})
			return nil
		}
		if info.Size() == 0 {
			res.Skipped = append(res.Skipped, Skipped{Path: rel, Reason: ReasonEmpty})
			return nil
		}

		content, readErr := os.ReadFile(absPath)
		if readErr != nil {
			res.Skipped = append(res.Skipped, Skipped{Path: rel, Reason: ReasonExcluded})
			return nil
		}
		if IsBinary(content) {
			res.Skipped = append(res.Skipped, Skipped{Path: rel, Reason: ReasonBinary})
			return nil
		}
		if IsGenerated(rel, content) {
			res.Skipped = append(res.Skipped, Skipped{Path: rel, Reason: ReasonGenerated})
			return nil
		}

		res.Candidates = append(res.Candidates, Candidate{
			Path:     rel,
			AbsPath:  absPath,
			Language: Language(rel),
			Size:     info.Size(),
		})
		return nil
	})
	if walkErr != nil {
		return Result{}, walkErr
	}
	return res, nil
}

// Excluded reports whether a repository-relative path is excluded by the rules.
// Exposed for unit testing the rule semantics in isolation.
func (d *Detector) Excluded(rel string) bool { return d.excluded(rel) }

// excluded applies the hard core exclusions first (non-overridable), then the
// ordered project rules with "!" re-include and last-match-wins.
func (d *Detector) excluded(file string) bool {
	file = strings.TrimPrefix(file, "/")
	trimmed := strings.TrimSuffix(file, "/")
	// Core exclusions cannot be re-included by project rules.
	for _, pat := range d.core {
		if matchPattern(pat, trimmed) {
			return true
		}
	}
	excluded := false
	for _, raw := range d.rules {
		neg := strings.HasPrefix(raw, "!")
		pat := strings.TrimPrefix(raw, "!")
		if matchPattern(pat, trimmed) {
			excluded = !neg
		}
	}
	return excluded
}

func matchPattern(pat, file string) bool {
	pat = strings.TrimSpace(pat)
	pat = strings.TrimSuffix(pat, "/")
	if pat == "" {
		return false
	}
	// Directory prefix match: "vendor" matches "vendor/foo/bar.go".
	if file == pat || strings.HasPrefix(file, pat+"/") {
		return true
	}
	if ok, _ := path.Match(pat, file); ok {
		return true
	}
	if ok, _ := path.Match(pat, path.Base(file)); ok {
		return true
	}
	return false
}

// IsBinary reports whether content looks like a binary blob: a NUL byte in the
// first 8 KiB, or a high proportion of non-text bytes.
func IsBinary(content []byte) bool {
	const sniff = 8192
	if len(content) > sniff {
		content = content[:sniff]
	}
	if bytes.IndexByte(content, 0) >= 0 {
		return true
	}
	var nonText int
	for _, b := range content {
		if b < 0x09 || (b > 0x0d && b < 0x20) {
			nonText++
		}
	}
	return len(content) > 0 && nonText*100/len(content) > 30
}

// IsGenerated reports whether a file is machine-generated and should be skipped
// from indexing: lockfiles, vendored bundles, or a "Code generated ... DO NOT
// EDIT" marker in the first few lines (the Go convention, widely reused).
func IsGenerated(rel string, content []byte) bool {
	base := strings.ToLower(path.Base(rel))
	switch base {
	case "go.sum", "package-lock.json", "yarn.lock", "pnpm-lock.yaml",
		"poetry.lock", "cargo.lock", "composer.lock", "gemfile.lock":
		return true
	}
	head := content
	if len(head) > 1024 {
		head = head[:1024]
	}
	return bytes.Contains(head, []byte("Code generated")) && bytes.Contains(head, []byte("DO NOT EDIT"))
}

// extLang maps a file extension to a language label for the parser stage.
var extLang = map[string]string{
	".go": "go", ".py": "python", ".js": "javascript", ".jsx": "javascript",
	".ts": "typescript", ".tsx": "typescript", ".java": "java", ".rb": "ruby",
	".rs": "rust", ".c": "c", ".h": "c", ".cpp": "cpp", ".cc": "cpp",
	".hpp": "cpp", ".cs": "csharp", ".php": "php", ".kt": "kotlin",
	".swift": "swift", ".scala": "scala", ".sh": "shell", ".sql": "sql",
	".md": "markdown", ".rst": "restructuredtext", ".yaml": "yaml",
	".yml": "yaml", ".json": "json", ".toml": "toml", ".html": "html",
	".css": "css", ".proto": "protobuf",
}

// Language returns the language label for a path, or "" when unknown.
func Language(rel string) string {
	return extLang[strings.ToLower(path.Ext(rel))]
}
