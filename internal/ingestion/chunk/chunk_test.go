package chunk_test

import (
	"fmt"
	"math/rand"
	"testing"

	"github.com/adverax/codeatlas/internal/ingestion/chunk"
)

func TestContentHash_DependsOnTextTypeAndSymbol(t *testing.T) {
	t.Parallel()
	base, err := chunk.New(chunk.Params{ProjectID: "p", Content: "hello", Type: chunk.TypeText, SymbolName: "s"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	same, _ := chunk.New(chunk.Params{ProjectID: "p2", Content: "hello", Type: chunk.TypeText, SymbolName: "s", FilePath: "x.txt"})
	if base.ContentHash() != same.ContentHash() {
		t.Fatal("content_hash must ignore project_id and file_path (ADR-0005: text+type+symbol only)")
	}
	for _, diff := range []chunk.Params{
		{ProjectID: "p", Content: "HELLO", Type: chunk.TypeText, SymbolName: "s"},
		{ProjectID: "p", Content: "hello", Type: chunk.TypeMarkdownSection, SymbolName: "s"},
		{ProjectID: "p", Content: "hello", Type: chunk.TypeText, SymbolName: "other"},
	} {
		c, _ := chunk.New(diff)
		if c.ContentHash() == base.ContentHash() {
			t.Fatalf("content_hash collision: %+v hashed same as base", diff)
		}
	}
}

// TestProperty_INV006_EmbeddedChunkHasExactlyOneEmbedding asserts the INV-006
// invariant over randomized chunks: an unembedded chunk reports HasEmbedding()
// false; Embed with an empty vector is rejected; Embed with any non-empty vector
// yields a chunk that has exactly that one embedding.
func TestProperty_INV006_EmbeddedChunkHasExactlyOneEmbedding(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewSource(1006))
	for i := 0; i < 500; i++ {
		c, err := chunk.New(chunk.Params{
			ProjectID: "proj",
			Content:   fmt.Sprintf("content-%d-%d", i, rng.Int()),
			Type:      chunk.TypeText,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if c.HasEmbedding() {
			t.Fatal("a freshly parsed chunk must not yet have an embedding")
		}
		if _, err := c.Embed(nil); err != chunk.ErrNoEmbedding {
			t.Fatalf("Embed(nil) err = %v, want ErrNoEmbedding", err)
		}
		dim := 1 + rng.Intn(8)
		vec := make([]float32, dim)
		for d := range vec {
			vec[d] = rng.Float32()
		}
		embedded, err := c.Embed(vec)
		if err != nil {
			t.Fatalf("Embed: %v", err)
		}
		if !embedded.HasEmbedding() {
			t.Fatal("INV-006 violated: embedded chunk reports no embedding")
		}
		if got := len(embedded.Embedding()); got != dim {
			t.Fatalf("embedding dim = %d, want %d (exactly one embedding stored)", got, dim)
		}
		// Immutability: embedding the copy must not have mutated the original.
		if c.HasEmbedding() {
			t.Fatal("Embed must not mutate the receiver")
		}
	}
}

// TestProperty_INV007_SetHasNoDuplicateContentHash asserts INV-007 over randomized
// chunk lists that intentionally contain duplicates: after adding all of them to a
// Set, no two stored chunks share a content_hash and the count equals the number
// of distinct hashes — duplicates are reused, never stored twice.
func TestProperty_INV007_SetHasNoDuplicateContentHash(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewSource(1007))
	for iter := 0; iter < 200; iter++ {
		n := 1 + rng.Intn(40)
		// Draw from a small content pool so collisions are frequent.
		poolSize := 1 + rng.Intn(10)
		set := chunk.NewSet()
		distinct := make(map[string]bool)
		added := 0
		for i := 0; i < n; i++ {
			content := fmt.Sprintf("text-%d", rng.Intn(poolSize))
			c, err := chunk.New(chunk.Params{ProjectID: "p", Content: content, Type: chunk.TypeText})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if set.Add(c) {
				added++
			}
			distinct[c.ContentHash()] = true
		}
		if set.Len() != len(distinct) {
			t.Fatalf("Set.Len()=%d, want %d distinct hashes", set.Len(), len(distinct))
		}
		if added != len(distinct) {
			t.Fatalf("Add returned true %d times, want %d (one per distinct hash)", added, len(distinct))
		}
		seen := make(map[string]bool)
		for _, c := range set.Chunks() {
			h := c.ContentHash()
			if seen[h] {
				t.Fatalf("INV-007 violated: duplicate content_hash %s in Set", h)
			}
			seen[h] = true
		}
	}
}

func TestHeadingPathString(t *testing.T) {
	t.Parallel()
	c, err := chunk.New(chunk.Params{
		ProjectID:   "p",
		Content:     "body",
		Type:        chunk.TypeMarkdownSection,
		HeadingPath: []string{"README.md", "Getting Started", "Database Setup"},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if got, want := c.HeadingPathString(), "README.md > Getting Started > Database Setup"; got != want {
		t.Fatalf("HeadingPathString()=%q, want %q", got, want)
	}
}

func TestNew_Validation(t *testing.T) {
	t.Parallel()
	if _, err := chunk.New(chunk.Params{Content: "x"}); err != chunk.ErrNoProject {
		t.Fatalf("missing project err = %v, want ErrNoProject", err)
	}
	if _, err := chunk.New(chunk.Params{ProjectID: "p"}); err != chunk.ErrEmptyContent {
		t.Fatalf("empty content err = %v, want ErrEmptyContent", err)
	}
}

// TestContentHash_NULSeparatorPreventsFieldSplitCollision verifies that the NUL
// byte separator between (content, chunk_type, symbol_name) prevents field-split
// collisions that would otherwise arise from naive concatenation.
//
// Without the separator, content="ab"+type="c"+symbol="d" and
// content="a"+type="bc"+symbol="d" both produce SHA-256("abcd"), colliding. With
// the separator they produce SHA-256("ab\x00c\x00d") and SHA-256("a\x00bc\x00d"),
// which are distinct.
func TestContentHash_NULSeparatorPreventsFieldSplitCollision(t *testing.T) {
	t.Parallel()
	// Pair 1: content splits differently across content/type boundary.
	c1, err := chunk.New(chunk.Params{ProjectID: "p", Content: "ab", Type: chunk.Type("c"), SymbolName: "d"})
	if err != nil {
		t.Fatalf("New c1: %v", err)
	}
	c2, err := chunk.New(chunk.Params{ProjectID: "p", Content: "a", Type: chunk.Type("bc"), SymbolName: "d"})
	if err != nil {
		t.Fatalf("New c2: %v", err)
	}
	if c1.ContentHash() == c2.ContentHash() {
		t.Fatalf("field-split collision: %q and %q produce the same hash %s; "+
			"NUL separator must disambiguate", "ab|c|d", "a|bc|d", c1.ContentHash())
	}

	// Pair 2: content splits across type/symbol boundary.
	c3, err := chunk.New(chunk.Params{ProjectID: "p", Content: "x", Type: chunk.Type("yz"), SymbolName: "w"})
	if err != nil {
		t.Fatalf("New c3: %v", err)
	}
	c4, err := chunk.New(chunk.Params{ProjectID: "p", Content: "x", Type: chunk.Type("y"), SymbolName: "zw"})
	if err != nil {
		t.Fatalf("New c4: %v", err)
	}
	if c3.ContentHash() == c4.ContentHash() {
		t.Fatalf("field-split collision: %q and %q produce the same hash %s", "x|yz|w", "x|y|zw", c3.ContentHash())
	}
}
