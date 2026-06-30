// Package chunk holds the Chunk aggregate (AGG-003) of the CTX-002 Ingestion
// bounded context.
//
// A Chunk is a parsed unit of content — a Markdown section, a bounded block of
// plain text, or a SQL statement group — carrying the structural metadata that
// retrieval needs (file path, line range, symbol name, language, chunk type) and
// a content_hash that drives deduplication across reindexes (ADR-0005). The
// aggregate is pure domain: it imports no infrastructure and enforces the
// invariants from domain/aggregates.yml inside its constructors and methods:
//
//   - INV-006: a Chunk must have exactly one associated Embedding after the
//     IngestionJob that created it completes. Embed enforces a non-empty vector;
//     a Chunk that has not been embedded reports HasEmbedding()==false.
//   - INV-007: within one (project_id, snapshot_id) two Chunks must not share a
//     content_hash — a duplicate signals reuse. Set is the in-memory guard that
//     collapses duplicates before persistence.
//   - INV-008: a Chunk must never contain a raw secret value. This is enforced
//     upstream by the secret gate (a file with a detected secret is excluded from
//     chunking entirely), so a Chunk only ever sees secret-free content.
package chunk

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
)

// Type classifies a Chunk by the parser that produced it.
type Type string

const (
	// TypeMarkdownSection is a Markdown section delimited by a heading (FR-003).
	TypeMarkdownSection Type = "markdown_section"
	// TypeText is a bounded block of plain text / unsupported-language source
	// produced by the size+overlap splitter (FR-004).
	TypeText Type = "text"
	// TypeSQL is a SQL statement group produced by the text-level SQL splitter; it
	// carries migration-order metadata in SymbolName (full AST is CARD-012).
	TypeSQL Type = "sql"
	// TypeTextFallback is a bounded text block emitted when a Level-2 AST parser
	// (Go/Java) fails on a file and the chunker degrades to the size+overlap
	// splitter for that file (FR-005, AC-014). It is distinct from TypeText so the
	// fallback is observable and so a later successful parse re-embeds (ADR-0005).
	TypeTextFallback Type = "text_fallback"

	// Go AST chunk types (CARD-012, FR-005): one structural element per chunk.
	TypeGoPackage   Type = "go_package"
	TypeGoImports   Type = "go_imports"
	TypeGoConst     Type = "go_const"
	TypeGoVar       Type = "go_var"
	TypeGoType      Type = "go_type"
	TypeGoStruct    Type = "go_struct"
	TypeGoInterface Type = "go_interface"
	TypeGoFunc      Type = "go_func"
	TypeGoMethod    Type = "go_method"

	// Java structural chunk types (CARD-012, FR-005).
	TypeJavaImports     Type = "java_imports"
	TypeJavaClass       Type = "java_class"
	TypeJavaInterface   Type = "java_interface"
	TypeJavaEnum        Type = "java_enum"
	TypeJavaMethod      Type = "java_method"
	TypeJavaConstructor Type = "java_constructor"

	// SQL statement-level chunk types (CARD-012, FR-005, AC-015).
	TypeSQLCreateTable    Type = "sql_create_table"
	TypeSQLAlterTable     Type = "sql_alter_table"
	TypeSQLCreateIndex    Type = "sql_create_index"
	TypeSQLCreateView     Type = "sql_create_view"
	TypeSQLCreateFunction Type = "sql_create_function"
	TypeSQLCreateTrigger  Type = "sql_create_trigger"
	TypeSQLStatement      Type = "sql_statement"
)

// Errors returned by the aggregate when a construction would violate an invariant.
var (
	// ErrEmptyContent signals a Chunk constructed with no content.
	ErrEmptyContent = errors.New("chunk: content is required")
	// ErrNoProject signals a Chunk constructed without a project id.
	ErrNoProject = errors.New("chunk: project_id is required")
	// ErrNoEmbedding signals an Embed call with an empty vector (INV-006).
	ErrNoEmbedding = errors.New("chunk: an embedding must have at least one dimension")
)

// Params are the structural inputs to a parsed (not-yet-embedded) Chunk.
type Params struct {
	ProjectID   string
	Content     string
	Type        Type
	SymbolName  string
	FilePath    string
	Language    string
	StartLine   int
	EndLine     int
	HeadingPath []string
	// Metadata carries the optional structural attributes an AST-aware parser
	// extracts (CARD-012, FR-005): package_name, receiver_name, imports for Go;
	// class_name, method_name, stereotype for Java; table_name, operation_type,
	// migration_order for SQL. It is descriptive only and is deliberately NOT part
	// of ContentHash — dedup keys on (content, chunk_type, symbol_name) per
	// ADR-0005, so enriching metadata never re-embeds an otherwise-identical chunk.
	Metadata map[string]string
}

// Chunk is the AGG-003 aggregate root. Its zero value is invalid; construct one
// with New. A Chunk is immutable: Embed returns a new Chunk carrying the vector.
type Chunk struct {
	projectID   string
	content     string
	chunkType   Type
	symbolName  string
	filePath    string
	language    string
	startLine   int
	endLine     int
	headingPath []string
	metadata    map[string]string
	embedding   []float32
}

// New constructs a parsed Chunk without an embedding. It validates the mandatory
// fields; the embedding is attached later via Embed once the provider returns a
// vector (or a reused one is found).
func New(p Params) (Chunk, error) {
	if p.ProjectID == "" {
		return Chunk{}, ErrNoProject
	}
	if p.Content == "" {
		return Chunk{}, ErrEmptyContent
	}
	t := p.Type
	if t == "" {
		t = TypeText
	}
	return Chunk{
		projectID:   p.ProjectID,
		content:     p.Content,
		chunkType:   t,
		symbolName:  p.SymbolName,
		filePath:    p.FilePath,
		language:    p.Language,
		startLine:   p.StartLine,
		endLine:     p.EndLine,
		headingPath: append([]string(nil), p.HeadingPath...),
		metadata:    copyMeta(p.Metadata),
	}, nil
}

// copyMeta returns a defensive copy of m (nil for an empty map) so a Chunk never
// shares its metadata map with the caller.
func copyMeta(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// ContentHash returns SHA-256(content \x00 chunk_type \x00 symbol_name) (ADR-0005).
// The three fields are joined with a NUL byte separator to prevent field-split
// collisions (e.g. content="ab",type="c" and content="a",type="bc" would
// concatenate identically without the separator). It is the deduplication key: an
// unchanged hash in a prior snapshot reuses the stored embedding (INV-007, FR-017).
func (c Chunk) ContentHash() string {
	h := sha256.New()
	h.Write([]byte(c.content))
	h.Write([]byte{0})
	h.Write([]byte(c.chunkType))
	h.Write([]byte{0})
	h.Write([]byte(c.symbolName))
	return hex.EncodeToString(h.Sum(nil))
}

// Embed attaches exactly one embedding to the Chunk (INV-006) and returns the
// embedded copy. An empty vector is rejected so a completed Chunk can never lack
// its embedding.
func (c Chunk) Embed(vec []float32) (Chunk, error) {
	if len(vec) == 0 {
		return Chunk{}, ErrNoEmbedding
	}
	c.embedding = append([]float32(nil), vec...)
	return c, nil
}

// HasEmbedding reports whether the Chunk carries its single embedding (INV-006).
func (c Chunk) HasEmbedding() bool { return len(c.embedding) > 0 }

// Accessors (read-only projections).

func (c Chunk) ProjectID() string  { return c.projectID }
func (c Chunk) Content() string    { return c.content }
func (c Chunk) Type() Type         { return c.chunkType }
func (c Chunk) SymbolName() string { return c.symbolName }
func (c Chunk) FilePath() string   { return c.filePath }
func (c Chunk) Language() string   { return c.language }
func (c Chunk) StartLine() int     { return c.startLine }
func (c Chunk) EndLine() int       { return c.endLine }
func (c Chunk) HeadingPath() []string {
	return append([]string(nil), c.headingPath...)
}

// Embedding returns a copy of the attached embedding, or nil when unembedded.
func (c Chunk) Embedding() []float32 {
	return append([]float32(nil), c.embedding...)
}

// Metadata returns a copy of the chunk's structural metadata (CARD-012), or nil
// when none was attached. The copy keeps the aggregate immutable.
func (c Chunk) Metadata() map[string]string { return copyMeta(c.metadata) }

// Meta returns the value of a single metadata key (empty string when absent),
// avoiding a map copy for the common single-field lookup.
func (c Chunk) Meta(key string) string { return c.metadata[key] }

// HeadingPathString renders the heading path as "A > B > C" for display and
// retrieval breadcrumbs (FR-003); empty for non-Markdown chunks.
func (c Chunk) HeadingPathString() string {
	return strings.Join(c.headingPath, " > ")
}

// Set is the in-memory guard for INV-007: within one (project_id, snapshot_id)
// no two Chunks may share a content_hash. Add collapses duplicates so the
// pipeline embeds and persists each distinct chunk exactly once. The zero Set is
// not usable; construct one with NewSet.
type Set struct {
	byHash map[string]Chunk
	order  []string
}

// NewSet returns an empty deduplicating Set.
func NewSet() *Set {
	return &Set{byHash: make(map[string]Chunk)}
}

// Add inserts c keyed by its content_hash. It returns false when a chunk with the
// same content_hash is already present (a duplicate to be reused, not stored
// twice) — the INV-007 guarantee.
func (s *Set) Add(c Chunk) bool {
	h := c.ContentHash()
	if _, ok := s.byHash[h]; ok {
		return false
	}
	s.byHash[h] = c
	s.order = append(s.order, h)
	return true
}

// Len reports the number of distinct chunks (distinct content_hashes).
func (s *Set) Len() int { return len(s.order) }

// Chunks returns the distinct chunks in insertion order.
func (s *Set) Chunks() []Chunk {
	out := make([]Chunk, 0, len(s.order))
	for _, h := range s.order {
		out = append(out, s.byHash[h])
	}
	return out
}
