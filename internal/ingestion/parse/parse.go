// Package parse implements the Parser & Chunker (COMP-012) of the CTX-002
// Ingestion bounded context, dispatching by language between Level-1 text
// chunking and Level-2 AST-aware chunking.
//
// Markdown is chunked by section with the heading path preserved (FR-003, e.g.
// "README.md > Getting Started > Database Setup"). Go, Java and SQL are chunked
// structurally (FR-005, CARD-012): Go via go/parser (one func/method/type per
// chunk with package/receiver/imports metadata, sub-package goast), Java via a
// brace-aware structural parser (classes/methods + Spring stereotypes, javaast),
// and SQL at the statement level (one DDL per chunk with table/operation/migration
// metadata, sqlast). Every other language (Python, Ruby, ...) falls back to the
// bounded-size splitter with overlap (FR-004, ≤MaxTokens per chunk). A Go/Java
// file that fails AST parsing degrades to the text splitter tagged
// TypeTextFallback so the file is still indexed (AC-014). content_hash keys on
// (content, chunk_type, symbol_name) per ADR-0005, so AST chunks dedup on their
// symbol across reindexes.
//
// Binary and empty files never reach the chunker — they are filtered upstream by
// the structure detector (COMP-010); files with a detected secret are excluded by
// the secret gate before chunking (INV-008), so the chunker only ever sees
// secret-free text.
package parse

import (
	"bytes"
	"fmt"
	"path"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/adverax/codeatlas/internal/ingestion/chunk"
	"github.com/adverax/codeatlas/internal/ingestion/parse/astx"
	"github.com/adverax/codeatlas/internal/ingestion/parse/goast"
	"github.com/adverax/codeatlas/internal/ingestion/parse/javaast"
	"github.com/adverax/codeatlas/internal/ingestion/parse/sqlast"
)

// Defaults for the bounded-size splitter (FR-004: ≤512 tokens with overlap).
const (
	// DefaultMaxTokens is the upper bound on a chunk's token count.
	DefaultMaxTokens = 512
	// DefaultOverlapTokens is the number of trailing tokens repeated at the start
	// of the next chunk so a concept spanning a boundary survives in both.
	DefaultOverlapTokens = 64
)

// Error is a chunking failure that names the parser stage so the orchestrator can
// label the FileFailed record (AC-010: parser=markdown).
type Error struct {
	Parser string
	Err    error
}

func (e *Error) Error() string { return fmt.Sprintf("%s: %v", e.Parser, e.Err) }
func (e *Error) Unwrap() error { return e.Err }

// Options tunes the chunker. The zero Options is valid and uses the defaults.
type Options struct {
	MaxTokens     int
	OverlapTokens int
}

func (o Options) normalized() Options {
	if o.MaxTokens <= 0 {
		o.MaxTokens = DefaultMaxTokens
	}
	if o.OverlapTokens < 0 || o.OverlapTokens >= o.MaxTokens {
		o.OverlapTokens = DefaultOverlapTokens
	}
	if o.OverlapTokens >= o.MaxTokens {
		o.OverlapTokens = o.MaxTokens / 8
	}
	return o
}

// Chunker is a reusable, stateless chunker. Construct one with New, or use the
// package-level Chunk helper for the defaults.
type Chunker struct {
	opts Options
}

// New returns a Chunker with the given options (defaults applied for zero values).
func New(opts Options) *Chunker { return &Chunker{opts: opts.normalized()} }

// Chunk splits content for one file using the default options.
func Chunk(projectID, filePath, language string, content []byte) ([]chunk.Chunk, error) {
	return New(Options{}).Chunk(projectID, filePath, language, content)
}

// Chunk splits content into Level-1 chunks. language selects the strategy:
// "markdown" → section splitter, "sql" → SQL text splitter, anything else →
// bounded-size text splitter. A malformed Markdown front-matter block yields an
// *Error with Parser="markdown" (AC-010). An all-whitespace file yields no
// chunks and no error (the orchestrator never indexes it as a chunk). Binary
// content (NUL byte present) also yields no chunks and no error — binary files
// are filtered upstream by the structure detector (COMP-010) but the chunker
// guards defensively.
func (c *Chunker) Chunk(projectID, filePath, language string, content []byte) ([]chunk.Chunk, error) {
	if isBinaryContent(content) {
		return nil, nil
	}
	text := string(content)
	switch strings.ToLower(language) {
	case "markdown":
		return c.chunkMarkdown(projectID, filePath, text)
	case "sql":
		return c.chunkSQL(projectID, filePath, content, text)
	case "go", "golang":
		return c.chunkGo(projectID, filePath, content, text)
	case "java":
		return c.chunkJava(projectID, filePath, content, text)
	default:
		return c.chunkText(projectID, filePath, language, text)
	}
}

// chunkGo performs Level-2 AST-aware chunking of Go source (FR-005, AC-013). A
// syntax error degrades to the Level-1 size+overlap splitter for that file, with
// the chunks tagged TypeTextFallback so the fallback is observable (AC-014) — the
// chunker never returns an error for malformed Go, so the file is still indexed.
func (c *Chunker) chunkGo(projectID, filePath string, content []byte, text string) ([]chunk.Chunk, error) {
	segs, err := goast.Parse(content)
	if err != nil {
		return c.chunkTextAs(projectID, filePath, "go", text, chunk.TypeTextFallback)
	}
	return astx.ToChunks(projectID, filePath, "go", segs, c.opts.MaxTokens)
}

// chunkJava performs structural chunking of Java source (FR-005). A structural
// inconsistency degrades to text chunking tagged TypeTextFallback.
func (c *Chunker) chunkJava(projectID, filePath string, content []byte, text string) ([]chunk.Chunk, error) {
	segs, err := javaast.Parse(content)
	if err != nil {
		return c.chunkTextAs(projectID, filePath, "java", text, chunk.TypeTextFallback)
	}
	return astx.ToChunks(projectID, filePath, "java", segs, c.opts.MaxTokens)
}

var headingRE = regexp.MustCompile(`^(#{1,6})\s+(.+?)\s*#*\s*$`)

type heading struct {
	level int
	text  string
}

// chunkMarkdown splits Markdown by heading, preserving the heading path. A section
// larger than MaxTokens is sub-split by the bounded-size splitter while keeping
// the same heading path (FR-003 + FR-004).
func (c *Chunker) chunkMarkdown(projectID, filePath, text string) ([]chunk.Chunk, error) {
	body, startOffset, err := stripFrontMatter(text)
	if err != nil {
		return nil, &Error{Parser: "markdown", Err: err}
	}
	lines := splitLines(body)

	var (
		out      []chunk.Chunk
		stack    []heading
		secLines []string
		secStart = startOffset + 1
		symbol   string
	)

	flush := func(endLine int) error {
		if strings.TrimSpace(strings.Join(secLines, "\n")) == "" {
			return nil
		}
		hp := headingPath(filePath, stack)
		built, berr := c.emitSection(projectID, filePath, symbol, hp, secLines, secStart, endLine)
		if berr != nil {
			return berr
		}
		out = append(out, built...)
		return nil
	}

	for i, line := range lines {
		lineNo := startOffset + 1 + i
		if m := headingRE.FindStringSubmatch(line); m != nil {
			// New heading: flush the section accumulated so far.
			if err := flush(lineNo - 1); err != nil {
				return nil, &Error{Parser: "markdown", Err: err}
			}
			level := len(m[1])
			title := strings.TrimSpace(m[2])
			for len(stack) > 0 && stack[len(stack)-1].level >= level {
				stack = stack[:len(stack)-1]
			}
			stack = append(stack, heading{level: level, text: title})
			symbol = title
			secLines = []string{line}
			secStart = lineNo
			continue
		}
		secLines = append(secLines, line)
	}
	if err := flush(startOffset + len(lines)); err != nil {
		return nil, &Error{Parser: "markdown", Err: err}
	}
	return out, nil
}

// emitSection turns one Markdown section into one or more chunks (sub-splitting an
// oversized section), all sharing the heading path and leaf-heading symbol.
func (c *Chunker) emitSection(projectID, filePath, symbol string, hp, lines []string, startLine, endLine int) ([]chunk.Chunk, error) {
	if tokenCount(strings.Join(lines, "\n")) <= c.opts.MaxTokens {
		built, err := chunk.New(chunk.Params{
			ProjectID:   projectID,
			Content:     strings.Join(lines, "\n"),
			Type:        chunk.TypeMarkdownSection,
			SymbolName:  symbol,
			FilePath:    filePath,
			Language:    "markdown",
			StartLine:   startLine,
			EndLine:     endLine,
			HeadingPath: hp,
		})
		if err != nil {
			return nil, err
		}
		return []chunk.Chunk{built}, nil
	}
	pieces := c.splitLines(lines, startLine)
	out := make([]chunk.Chunk, 0, len(pieces))
	for _, p := range pieces {
		built, err := chunk.New(chunk.Params{
			ProjectID:   projectID,
			Content:     p.text,
			Type:        chunk.TypeMarkdownSection,
			SymbolName:  symbol,
			FilePath:    filePath,
			Language:    "markdown",
			StartLine:   p.startLine,
			EndLine:     p.endLine,
			HeadingPath: hp,
		})
		if err != nil {
			return nil, err
		}
		out = append(out, built)
	}
	return out, nil
}

// chunkSQL performs Level-2 statement-level chunking of SQL (FR-005, AC-015):
// one chunk per DDL statement (CREATE/ALTER TABLE, CREATE INDEX/VIEW/FUNCTION/
// TRIGGER) carrying table_name, operation_type and migration_order. If the
// statement scanner yields nothing usable it degrades to the Level-1 text SQL
// splitter so the file is still indexed.
func (c *Chunker) chunkSQL(projectID, filePath string, content []byte, text string) ([]chunk.Chunk, error) {
	segs, err := sqlast.Parse(content, filePath)
	if err != nil || len(segs) == 0 {
		return c.chunkSQLText(projectID, filePath, text)
	}
	return astx.ToChunks(projectID, filePath, "sql", segs, c.opts.MaxTokens)
}

// chunkSQLText is the CARD-005 text-level SQL fallback: bounded blocks tagged with
// the filename-derived migration order. Used only when statement scanning yields
// no statements (e.g. a comment-only or seed-data file).
func (c *Chunker) chunkSQLText(projectID, filePath, text string) ([]chunk.Chunk, error) {
	order := migrationOrder(filePath)
	symbol := ""
	meta := map[string]string{}
	if order != "" {
		symbol = "migration:" + order
		meta[astx.MetaMigrationOrder] = order
	}
	pieces := c.splitLines(splitLines(text), 1)
	out := make([]chunk.Chunk, 0, len(pieces))
	for _, p := range pieces {
		built, err := chunk.New(chunk.Params{
			ProjectID:  projectID,
			Content:    p.text,
			Type:       chunk.TypeSQL,
			SymbolName: symbol,
			FilePath:   filePath,
			Language:   "sql",
			StartLine:  p.startLine,
			EndLine:    p.endLine,
			Metadata:   meta,
		})
		if err != nil {
			return nil, err
		}
		out = append(out, built)
	}
	return out, nil
}

// chunkText is the bounded-size splitter for plain text and unsupported languages
// (FR-004): ≤MaxTokens tokens per chunk with OverlapTokens carried across each
// boundary.
func (c *Chunker) chunkText(projectID, filePath, language, text string) ([]chunk.Chunk, error) {
	return c.chunkTextAs(projectID, filePath, language, text, chunk.TypeText)
}

// chunkTextAs is the bounded-size splitter with a caller-chosen chunk type. The
// AST dispatch arms use it with chunk.TypeTextFallback so a Go/Java file that
// failed AST parsing is still indexed but observably degraded (AC-014).
func (c *Chunker) chunkTextAs(projectID, filePath, language, text string, typ chunk.Type) ([]chunk.Chunk, error) {
	pieces := c.splitLines(splitLines(text), 1)
	out := make([]chunk.Chunk, 0, len(pieces))
	for _, p := range pieces {
		built, err := chunk.New(chunk.Params{
			ProjectID: projectID,
			Content:   p.text,
			Type:      typ,
			FilePath:  filePath,
			Language:  language,
			StartLine: p.startLine,
			EndLine:   p.endLine,
		})
		if err != nil {
			return nil, err
		}
		out = append(out, built)
	}
	return out, nil
}

type piece struct {
	text      string
	startLine int
	endLine   int
}

// splitLines groups lines into ≤MaxTokens-token pieces with token overlap. baseLine
// is the 1-based line number of lines[0]. An all-whitespace input yields no pieces.
func (c *Chunker) splitLines(lines []string, baseLine int) []piece {
	var (
		out   []piece
		start = 0
	)
	for start < len(lines) {
		tokens := 0
		end := start
		for end < len(lines) {
			lt := tokenCount(lines[end])
			// Always take at least one line so a single oversized line still emits.
			if end > start && tokens+lt > c.opts.MaxTokens {
				break
			}
			tokens += lt
			end++
		}
		text := strings.Join(lines[start:end], "\n")
		if strings.TrimSpace(text) != "" {
			out = append(out, piece{
				text:      text,
				startLine: baseLine + start,
				endLine:   baseLine + end - 1,
			})
		}
		if end >= len(lines) {
			break
		}
		// Advance, repeating trailing lines until ~OverlapTokens are carried over.
		next := end
		carried := 0
		for next > start+1 && carried < c.opts.OverlapTokens {
			carried += tokenCount(lines[next-1])
			next--
		}
		start = next
	}
	return out
}

// frontMatterRE matches a leading YAML front-matter delimiter line.
var frontMatterDelim = "---"

// stripFrontMatter removes a leading YAML front-matter block ("---\n...\n---")
// and returns the remaining body plus the line offset of the body's first line.
// A front-matter block that opens but never closes, or contains invalid YAML, is
// a parse error (AC-010).
func stripFrontMatter(text string) (body string, startLine int, err error) {
	lines := splitLines(text)
	if len(lines) == 0 || strings.TrimRight(lines[0], " \t") != frontMatterDelim {
		return text, 0, nil
	}
	closeIdx := -1
	for i := 1; i < len(lines); i++ {
		if strings.TrimRight(lines[i], " \t") == frontMatterDelim {
			closeIdx = i
			break
		}
	}
	if closeIdx == -1 {
		return "", 0, fmt.Errorf("unterminated YAML front-matter block")
	}
	fm := strings.Join(lines[1:closeIdx], "\n")
	var into map[string]any
	if uerr := yaml.Unmarshal([]byte(fm), &into); uerr != nil {
		return "", 0, fmt.Errorf("malformed YAML front-matter: %w", uerr)
	}
	body = strings.Join(lines[closeIdx+1:], "\n")
	return body, closeIdx + 1, nil
}

// headingPath builds the breadcrumb [filePath, h1, h2, ...] for the current
// heading stack (FR-003).
func headingPath(filePath string, stack []heading) []string {
	hp := make([]string, 0, len(stack)+1)
	hp = append(hp, filePath)
	for _, h := range stack {
		hp = append(hp, h.text)
	}
	return hp
}

var migrationOrderRE = regexp.MustCompile(`^(\d+)`)

// migrationOrder extracts the leading numeric prefix of a SQL filename, the
// migration-order metadata (e.g. "0005_chunks.sql" → "0005").
func migrationOrder(filePath string) string {
	base := path.Base(filePath)
	if m := migrationOrderRE.FindStringSubmatch(base); m != nil {
		return m[1]
	}
	return ""
}

// splitLines splits on "\n" without dropping a trailing empty segment, so line
// numbering stays stable.
func splitLines(s string) []string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

// tokenCount estimates the token count of s as its whitespace-separated word
// count. It is a deterministic stand-in for a model tokenizer — adequate for the
// ≤512-token bound (FR-004) and stable across runs for testing.
func tokenCount(s string) int {
	return len(strings.Fields(s))
}

// isBinaryContent reports whether content looks like binary data by checking for
// a NUL byte, which is the primary indicator of a binary blob. Binary files are
// excluded upstream by the structure detector (COMP-010); this guard is a
// defensive second check so the chunker never emits garbage chunks for binary input.
func isBinaryContent(content []byte) bool {
	return bytes.IndexByte(content, 0) >= 0
}
