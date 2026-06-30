// Package assembly is the CTX-003 Context Assembler (COMP-020, FR-013). It turns a
// ranked list of retrieved chunks into a token-budgeted context for the LLM,
// greedily taking the highest-ranked chunks until the configured token budget (or
// chunk-count ceiling) is reached. It NEVER passes the whole project to the LLM
// (FR-013 hard constraint): the output is bounded regardless of project size.
//
// Every assembled entry carries the citation metadata later stages need (FR-013,
// INV-009): file path, line range, symbol name, and the snapshot/commit the chunk
// belongs to.
package assembly

import "github.com/adverax/codeatlas/internal/retrieval/search"

// Defaults for the token budget and chunk ceiling. They bound the LLM prompt so
// AC-038 holds (the prompt never exceeds the limit regardless of project size).
const (
	// DefaultMaxContextTokens is the greedy token budget for assembled chunks.
	DefaultMaxContextTokens = 4000
	// DefaultMaxContextChunks caps the number of chunks regardless of budget.
	DefaultMaxContextChunks = 50
)

// ContextChunk is one chunk admitted into the assembled context, with its
// citation metadata and the token cost it contributed.
type ContextChunk struct {
	ChunkID    string
	FilePath   string
	StartLine  int
	EndLine    int
	SymbolName string
	Language   string
	SnapshotID string
	CommitHash string
	Content    string
	Score      float64
	// Tokens is this chunk's estimated token cost as counted against the budget.
	Tokens int
}

// AssembledContext is the bounded result handed to the (future) generator. It is
// the seam CARD-007 consumes.
type AssembledContext struct {
	// Chunks are the admitted chunks in rank order (highest score first).
	Chunks []ContextChunk
	// TotalTokens is the sum of admitted chunk token costs (plus any reserved
	// conversation-context tokens). It never exceeds MaxTokens.
	TotalTokens int
	// MaxTokens is the budget that was enforced.
	MaxTokens int
	// Truncated reports whether at least one retrieved chunk was dropped because
	// the budget or chunk ceiling was reached.
	Truncated bool
}

// TokenCounter estimates the number of tokens in a piece of text. It is injectable
// so the budget can track the real model tokenizer; the default is a conservative
// character-based approximation.
type TokenCounter func(string) int

// approxTokens approximates token count as ceil(len/4) — a widely used heuristic
// for English/code (~4 characters per token). It over- rather than under-counts on
// short strings, keeping the budget conservative (it will never under-fill against
// a real tokenizer in a way that overflows the prompt).
func approxTokens(s string) int {
	if s == "" {
		return 0
	}
	return (len(s) + 3) / 4
}

// Options configure the assembler.
type Options struct {
	// MaxTokens is the greedy token budget. Defaults to DefaultMaxContextTokens.
	MaxTokens int
	// MaxChunks caps the admitted chunk count. Defaults to DefaultMaxContextChunks.
	MaxChunks int
	// CountTokens overrides the token estimator. Defaults to approxTokens.
	CountTokens TokenCounter
}

// Assembler builds token-budgeted contexts. It is stateless and safe for
// concurrent use.
type Assembler struct {
	maxTokens int
	maxChunks int
	count     TokenCounter
}

// New builds an Assembler, applying defaults for any zero option.
func New(opts Options) *Assembler {
	a := &Assembler{
		maxTokens: opts.MaxTokens,
		maxChunks: opts.MaxChunks,
		count:     opts.CountTokens,
	}
	if a.maxTokens <= 0 {
		a.maxTokens = DefaultMaxContextTokens
	}
	if a.maxChunks <= 0 {
		a.maxChunks = DefaultMaxContextChunks
	}
	if a.count == nil {
		a.count = approxTokens
	}
	return a
}

// Assemble greedily admits the highest-ranked hits until the token budget or the
// chunk ceiling is reached. reservedTokens is budget already consumed by prior
// conversation turns (FR-023): it is subtracted from the available budget so the
// combined prompt (conversation context + chunks) still respects MaxTokens.
//
// A single chunk larger than the whole remaining budget is skipped rather than
// admitted, so TotalTokens can never exceed MaxTokens (AC-038). Admission stops at
// the first chunk that does not fit and continues to mark the result truncated;
// it does not keep scanning for a smaller later chunk, preserving rank coherence.
func (a *Assembler) Assemble(hits []search.ChunkHit, reservedTokens int) AssembledContext {
	out := AssembledContext{MaxTokens: a.maxTokens}
	if reservedTokens < 0 {
		reservedTokens = 0
	}
	used := reservedTokens
	if used >= a.maxTokens {
		// Conversation context alone exhausts the budget: admit no chunks.
		out.TotalTokens = a.maxTokens
		out.Truncated = len(hits) > 0
		return out
	}

	for _, h := range hits {
		if len(out.Chunks) >= a.maxChunks {
			out.Truncated = true
			break
		}
		cost := a.count(h.Content)
		if used+cost > a.maxTokens {
			// This chunk does not fit; the remaining (lower-ranked) chunks are
			// dropped to keep the prompt within budget.
			out.Truncated = true
			break
		}
		used += cost
		out.Chunks = append(out.Chunks, ContextChunk{
			ChunkID:    h.ChunkID,
			FilePath:   h.FilePath,
			StartLine:  h.StartLine,
			EndLine:    h.EndLine,
			SymbolName: h.SymbolName,
			Language:   h.Language,
			SnapshotID: h.SnapshotID,
			CommitHash: h.CommitHash,
			Content:    h.Content,
			Score:      h.Score,
			Tokens:     cost,
		})
	}
	out.TotalTokens = used
	return out
}
