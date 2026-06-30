// Package astx holds the language-neutral plumbing shared by the Level-2
// AST-aware chunkers (goast, javaast, sqlast) of the CTX-002 Ingestion Parser &
// Chunker (COMP-012, FR-005).
//
// Each language parser turns source into a slice of Segment values — a structural
// unit (a Go function, a Java method, a SQL CREATE TABLE) with its symbol name,
// chunk type, line range and descriptive metadata. ToChunks then materialises
// those Segments as chunk.Chunk aggregates, sub-splitting any segment that exceeds
// the token budget while preserving the same symbol and metadata so a huge
// function still chunks within bounds (FR-004 ≤512-token guidance) without losing
// its identity (ADR-0005 content_hash keys on content+type+symbol).
package astx

import (
	"fmt"
	"strings"

	"github.com/adverax/codeatlas/internal/ingestion/chunk"
)

// Metadata keys for the structural attributes the AST parsers extract (FR-005).
// They are the stable contract retrieval reads, so they live here rather than as
// magic strings scattered across the parsers.
const (
	MetaPackageName    = "package_name"
	MetaReceiverName   = "receiver_name"
	MetaImports        = "imports"
	MetaRelatedSymbols = "related_symbols"
	MetaClassName      = "class_name"
	MetaMethodName     = "method_name"
	MetaStereotype     = "stereotype"
	MetaTableName      = "table_name"
	MetaOperationType  = "operation_type"
	MetaMigrationOrder = "migration_order"
	MetaPart           = "part" // e.g. "2/3" for a sub-split of an oversized segment
)

// Segment is one structural unit produced by a language parser before it becomes
// a chunk.Chunk. StartLine/EndLine are 1-based and inclusive.
type Segment struct {
	Type      chunk.Type
	Symbol    string
	StartLine int
	EndLine   int
	Content   string
	Metadata  map[string]string
}

// TokenCount estimates the token count of s as its whitespace-separated word
// count — the same deterministic stand-in the Level-1 splitter uses (FR-004), so
// the ≤512-token budget is consistent across both chunking levels.
func TokenCount(s string) int { return len(strings.Fields(s)) }

// ToChunks converts segments to chunk.Chunk aggregates. A segment within the
// token budget becomes one chunk; an oversized segment (e.g. a very large
// function) is sub-split line-wise into ≤maxTokens pieces that all keep the
// segment's symbol, type and metadata, tagged with a "part" marker so the pieces
// stay attributable to the parent symbol (FR-004 + FR-005).
func ToChunks(projectID, filePath, language string, segs []Segment, maxTokens int) ([]chunk.Chunk, error) {
	if maxTokens <= 0 {
		maxTokens = 512
	}
	out := make([]chunk.Chunk, 0, len(segs))
	for _, seg := range segs {
		if strings.TrimSpace(seg.Content) == "" {
			continue
		}
		if TokenCount(seg.Content) <= maxTokens {
			c, err := chunk.New(chunk.Params{
				ProjectID:  projectID,
				Content:    seg.Content,
				Type:       seg.Type,
				SymbolName: seg.Symbol,
				FilePath:   filePath,
				Language:   language,
				StartLine:  seg.StartLine,
				EndLine:    seg.EndLine,
				Metadata:   seg.Metadata,
			})
			if err != nil {
				return nil, err
			}
			out = append(out, c)
			continue
		}
		pieces := splitSegment(seg, maxTokens)
		for i, p := range pieces {
			meta := cloneMeta(seg.Metadata)
			meta[MetaPart] = fmt.Sprintf("%d/%d", i+1, len(pieces))
			c, err := chunk.New(chunk.Params{
				ProjectID:  projectID,
				Content:    p.text,
				Type:       seg.Type,
				SymbolName: seg.Symbol,
				FilePath:   filePath,
				Language:   language,
				StartLine:  p.startLine,
				EndLine:    p.endLine,
				Metadata:   meta,
			})
			if err != nil {
				return nil, err
			}
			out = append(out, c)
		}
	}
	return out, nil
}

type piece struct {
	text      string
	startLine int
	endLine   int
}

// splitSegment greedily groups a segment's lines into ≤maxTokens-token pieces.
// At least one line is always taken so a single oversized line still emits.
func splitSegment(seg Segment, maxTokens int) []piece {
	lines := strings.Split(strings.ReplaceAll(seg.Content, "\r\n", "\n"), "\n")
	var out []piece
	start := 0
	for start < len(lines) {
		tokens := 0
		end := start
		for end < len(lines) {
			lt := TokenCount(lines[end])
			if end > start && tokens+lt > maxTokens {
				break
			}
			tokens += lt
			end++
		}
		text := strings.Join(lines[start:end], "\n")
		if strings.TrimSpace(text) != "" {
			out = append(out, piece{
				text:      text,
				startLine: seg.StartLine + start,
				endLine:   seg.StartLine + end - 1,
			})
		}
		start = end
	}
	if len(out) == 0 {
		out = append(out, piece{text: seg.Content, startLine: seg.StartLine, endLine: seg.EndLine})
	}
	return out
}

func cloneMeta(m map[string]string) map[string]string {
	out := make(map[string]string, len(m)+1)
	for k, v := range m {
		out[k] = v
	}
	return out
}
