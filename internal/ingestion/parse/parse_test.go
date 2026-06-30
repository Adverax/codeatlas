package parse_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/adverax/codeatlas/internal/ingestion/chunk"
	"github.com/adverax/codeatlas/internal/ingestion/parse"
	"github.com/adverax/codeatlas/internal/ingestion/parse/astx"
)

// TestIngestion_SkipsBinaryDocFiles covers AC-009: a binary file (e.g. a .docx
// blob with NUL bytes) passed to the chunker yields zero chunks and no error.
// Binary files are filtered upstream by the structure detector (COMP-010); the
// chunker also guards defensively so callers never receive garbage chunks.
func TestIngestion_SkipsBinaryDocFiles(t *testing.T) {
	t.Parallel()
	// A realistic binary blob: PNG magic bytes + NUL bytes mixed with printable data,
	// mirroring what a .docx / compiled binary would look like.
	binary := append([]byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}, // PNG magic
		[]byte("some binary\x00data\x00with\x00nuls and more content here")...)

	for _, lang := range []string{"text", "markdown", "python", "go"} {
		t.Run(lang, func(t *testing.T) {
			chunks, err := parse.Chunk("p", "file.bin", lang, binary)
			if err != nil {
				t.Fatalf("Chunk(%s): unexpected error for binary input: %v", lang, err)
			}
			if len(chunks) != 0 {
				t.Fatalf("Chunk(%s): got %d chunks for binary input, want 0", lang, len(chunks))
			}
		})
	}
}

func TestChunkMarkdown_PreservesHeadingPath(t *testing.T) {
	t.Parallel()
	md := strings.Join([]string{
		"# Getting Started",
		"some setup",
		"## Database Setup",
		"run the migration",
		"## Other",
		"unrelated",
	}, "\n")

	chunks, err := parse.Chunk("p", "README.md", "markdown", []byte(md))
	if err != nil {
		t.Fatalf("Chunk: %v", err)
	}
	var dbChunk *chunk.Chunk
	for i := range chunks {
		if chunks[i].SymbolName() == "Database Setup" {
			dbChunk = &chunks[i]
		}
	}
	if dbChunk == nil {
		t.Fatalf("no chunk for 'Database Setup'; got %d chunks", len(chunks))
	}
	if got, want := dbChunk.HeadingPathString(), "README.md > Getting Started > Database Setup"; got != want {
		t.Fatalf("heading path = %q, want %q", got, want)
	}
	if dbChunk.Type() != chunk.TypeMarkdownSection {
		t.Fatalf("chunk type = %q, want markdown_section", dbChunk.Type())
	}
	if dbChunk.StartLine() == 0 || dbChunk.EndLine() < dbChunk.StartLine() {
		t.Fatalf("bad line range: [%d,%d]", dbChunk.StartLine(), dbChunk.EndLine())
	}
}

// TestIngestion_HandlesMalformedMarkdownGracefully covers AC-010: a malformed YAML
// front-matter block yields a parser=markdown error and does not panic (graceful).
func TestIngestion_HandlesMalformedMarkdownGracefully(t *testing.T) {
	t.Parallel()
	for name, md := range map[string]string{
		"unterminated": "---\ntitle: x\nno closing fence\n",
		"invalid_yaml": "---\ntitle: : : bad\n  bad: [unclosed\n---\n# Body\ntext\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parse.Chunk("p", "doc.md", "markdown", []byte(md))
			if err == nil {
				t.Fatal("expected an error for malformed front-matter")
			}
			var pe *parse.Error
			if !errors.As(err, &pe) || pe.Parser != "markdown" {
				t.Fatalf("err = %v, want *parse.Error{Parser:markdown}", err)
			}
		})
	}
}

func TestChunkMarkdown_ValidFrontMatterStripped(t *testing.T) {
	t.Parallel()
	md := "---\ntitle: Hello\ntags: [a, b]\n---\n# Heading\nbody text\n"
	chunks, err := parse.Chunk("p", "doc.md", "markdown", []byte(md))
	if err != nil {
		t.Fatalf("Chunk: %v", err)
	}
	if len(chunks) == 0 {
		t.Fatal("expected at least one chunk after stripping front-matter")
	}
	for _, c := range chunks {
		if strings.Contains(c.Content(), "title: Hello") {
			t.Fatal("front-matter leaked into chunk content")
		}
	}
}

// TestIngestion_Level1TextChunkingForUnsupportedLanguage covers AC-011: a 500-line
// Python file (unsupported for AST) is split into ≥1 text chunks each ≤512 tokens,
// carrying file_path and line_range.
func TestIngestion_Level1TextChunkingForUnsupportedLanguage(t *testing.T) {
	t.Parallel()
	var b strings.Builder
	for i := 0; i < 500; i++ {
		fmt.Fprintf(&b, "def f_%d(): return compute(%d, %d, %d)\n", i, i, i*2, i*3)
	}
	chunks, err := parse.Chunk("p", "big.py", "python", []byte(b.String()))
	if err != nil {
		t.Fatalf("Chunk: %v", err)
	}
	if len(chunks) < 1 {
		t.Fatal("expected at least one chunk")
	}
	for _, c := range chunks {
		if got := len(strings.Fields(c.Content())); got > parse.DefaultMaxTokens {
			t.Fatalf("chunk has %d tokens, exceeds MaxTokens=%d", got, parse.DefaultMaxTokens)
		}
		if c.FilePath() != "big.py" {
			t.Fatalf("file_path = %q, want big.py", c.FilePath())
		}
		if c.StartLine() == 0 || c.EndLine() < c.StartLine() {
			t.Fatalf("bad line range: [%d,%d]", c.StartLine(), c.EndLine())
		}
		if c.Language() != "python" {
			t.Fatalf("language = %q, want python", c.Language())
		}
	}
}

func TestChunkText_OverlapAndBoundary(t *testing.T) {
	t.Parallel()
	// 40 lines of 10 tokens each = 400 tokens; with MaxTokens=100 we expect
	// multiple chunks with overlapping line ranges.
	var lines []string
	for i := 0; i < 40; i++ {
		lines = append(lines, fmt.Sprintf("%d a b c d e f g h i", i))
	}
	c := parse.New(parse.Options{MaxTokens: 100, OverlapTokens: 20})
	chunks, err := c.Chunk("p", "f.txt", "text", []byte(strings.Join(lines, "\n")))
	if err != nil {
		t.Fatalf("Chunk: %v", err)
	}
	if len(chunks) < 2 {
		t.Fatalf("expected multiple chunks, got %d", len(chunks))
	}
	for _, ch := range chunks {
		if got := len(strings.Fields(ch.Content())); got > 100 {
			t.Fatalf("chunk has %d tokens > 100", got)
		}
	}
	// Overlap: the second chunk must start at or before the first chunk's end line.
	if chunks[1].StartLine() > chunks[0].EndLine() {
		t.Fatalf("no overlap: chunk0 ends at %d, chunk1 starts at %d", chunks[0].EndLine(), chunks[1].StartLine())
	}
}

// TestChunkSQL_MigrationOrderMetadata verifies the CARD-012 statement-level SQL
// chunker still tags every chunk with the filename-derived migration_order, while
// now classifying each statement (CARD-012 upgrades the CARD-005 text-level path).
func TestChunkSQL_MigrationOrderMetadata(t *testing.T) {
	t.Parallel()
	sql := "CREATE TABLE foo (id int);\nINSERT INTO foo VALUES (1);\n"
	chunks, err := parse.Chunk("p", "migrations/0005_chunks.sql", "sql", []byte(sql))
	if err != nil {
		t.Fatalf("Chunk: %v", err)
	}
	if len(chunks) < 2 {
		t.Fatalf("expected statement-level chunks (CREATE + INSERT), got %d", len(chunks))
	}
	for _, c := range chunks {
		if c.Meta(astx.MetaMigrationOrder) != "0005" {
			t.Fatalf("migration_order = %q, want 0005", c.Meta(astx.MetaMigrationOrder))
		}
	}
	create := findBySymbol(chunks, "foo")
	if create == nil || create.Type() != chunk.TypeSQLCreateTable {
		t.Fatalf("expected a sql_create_table chunk for foo, got %+v", create)
	}
}

// TestIngestion_SkipsEmptyFiles covers AC-012: an empty (or all-whitespace) file
// produces no chunks and no error.
func TestIngestion_SkipsEmptyFiles(t *testing.T) {
	t.Parallel()
	for _, in := range []string{"", "   \n\t\n   \n"} {
		chunks, err := parse.Chunk("p", "x.txt", "text", []byte(in))
		if err != nil {
			t.Fatalf("Chunk: %v", err)
		}
		if len(chunks) != 0 {
			t.Fatalf("expected 0 chunks for whitespace input, got %d", len(chunks))
		}
	}
}
