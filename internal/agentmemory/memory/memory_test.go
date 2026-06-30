package memory

import (
	"errors"
	"strings"
	"testing"
	"testing/quick"
)

func validParams() Params {
	return Params{
		ProjectID:  "proj-1",
		Type:       TypeArchitectureDecision,
		Content:    "PostgreSQL chosen over MongoDB",
		Confidence: ConfidenceHigh,
		Citations:  []SourceCitation{{ChunkID: "chunk-1"}},
	}
}

func TestNew_Validation(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(p *Params)
		wantErr error
	}{
		{"ok", func(*Params) {}, nil},
		{"blank project", func(p *Params) { p.ProjectID = "  " }, ErrProjectRequired},
		{"invalid type", func(p *Params) { p.Type = "invalid_type" }, ErrInvalidMemoryType},
		{"blank content", func(p *Params) { p.Content = "   " }, ErrContentRequired},
		{"invalid confidence", func(p *Params) { p.Confidence = "guess" }, ErrInvalidConfidence},
		{"no citation", func(p *Params) { p.Citations = nil }, ErrNoCitation},
		{"empty citation", func(p *Params) { p.Citations = []SourceCitation{{}} }, ErrNoCitation},
		{"below threshold", func(p *Params) { p.Confidence = ConfidenceLow }, ErrBelowConfidenceThreshold},
		{"external citation accepted", func(p *Params) {
			p.Citations = []SourceCitation{{ExternalRef: "https://adr/0008"}}
		}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := validParams()
			tt.mutate(&p)
			_, err := New(p)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

// AC-067 building block: identical content+source yields an identical idempotency
// key (content_hash + source_key) regardless of citation order; different content
// or different sources yield a different key.
func TestNew_IdempotencyKeyStableAcrossCitationOrder(t *testing.T) {
	a, err := New(Params{
		ProjectID: "p", Type: TypeBusinessRule, Content: "payments use idempotency keys",
		Confidence: ConfidenceHigh, Citations: []SourceCitation{{ChunkID: "c1"}, {ChunkID: "c2"}},
	})
	if err != nil {
		t.Fatalf("New a: %v", err)
	}
	b, err := New(Params{
		ProjectID: "p", Type: TypeBusinessRule, Content: "  payments use idempotency keys  ",
		Confidence: ConfidenceHigh, Citations: []SourceCitation{{ChunkID: "c2"}, {ChunkID: "c1"}},
	})
	if err != nil {
		t.Fatalf("New b: %v", err)
	}
	if a.ContentHash() != b.ContentHash() || a.SourceKey() != b.SourceKey() {
		t.Fatalf("expected identical idempotency key; got (%s,%s) vs (%s,%s)",
			a.ContentHash(), a.SourceKey(), b.ContentHash(), b.SourceKey())
	}

	c, err := New(Params{
		ProjectID: "p", Type: TypeBusinessRule, Content: "payments use idempotency keys",
		Confidence: ConfidenceHigh, Citations: []SourceCitation{{ChunkID: "c3"}},
	})
	if err != nil {
		t.Fatalf("New c: %v", err)
	}
	if c.SourceKey() == a.SourceKey() {
		t.Fatalf("different sources must produce different source_key")
	}
}

// Property test for INV-011: New persists an entry IFF at least one source
// citation is present; with no present citation it always rejects (ErrNoCitation)
// regardless of the other fields.
func TestProperty_INV011_RequiresSourceCitation(t *testing.T) {
	f := func(content, chunkID string, withCitation bool) bool {
		p := Params{
			ProjectID:  "proj",
			Type:       TypeArchitectureDecision,
			Content:    "x-" + content, // guarantee non-blank content
			Confidence: ConfidenceHigh,
		}
		if withCitation && strings.TrimSpace(chunkID) != "" {
			p.Citations = []SourceCitation{{ChunkID: chunkID}}
		}
		_, err := New(p)
		hasPresentCitation := withCitation && strings.TrimSpace(chunkID) != ""
		if hasPresentCitation {
			return err == nil
		}
		return errors.Is(err, ErrNoCitation)
	}
	if err := quick.Check(f, &quick.Config{MaxCount: 1000}); err != nil {
		t.Fatal(err)
	}
}

// Property test for INV-012: an entry is accepted IFF it has a valid memory_type,
// non-empty content, a present citation, AND a confidence at or above the
// threshold. Violating any required field yields the corresponding rejection and
// never a persisted entry.
func TestProperty_INV012_RequiredFieldsAndThreshold(t *testing.T) {
	memTypes := []MemoryType{
		TypeArchitectureDecision, TypeBusinessRule, TypeConvention,
		TypeGlossaryTerm, TypeKnownRisk, "bogus", "",
	}
	confidences := []Confidence{ConfidenceHigh, ConfidenceMedium, ConfidenceLow, "nonsense", ""}

	f := func(typeIdx, confIdx uint8, content string, citeChunk string) bool {
		mt := memTypes[int(typeIdx)%len(memTypes)]
		conf := confidences[int(confIdx)%len(confidences)]
		cites := []SourceCitation(nil)
		if strings.TrimSpace(citeChunk) != "" {
			cites = []SourceCitation{{ChunkID: citeChunk}}
		}
		p := Params{ProjectID: "p", Type: mt, Content: content, Confidence: conf, Citations: cites}
		entry, err := New(p)

		validType := mt.Valid()
		nonBlank := strings.TrimSpace(content) != ""
		hasCite := len(cites) > 0
		meets := conf.Valid() && conf.MeetsThreshold(DefaultMinConfidence)
		wantOK := validType && nonBlank && conf.Valid() && hasCite && meets

		if wantOK {
			return err == nil && entry.Content() == strings.TrimSpace(content)
		}
		// Rejected: never returns a usable entry.
		return err != nil && entry.ID() == "" && entry.Content() == ""
	}
	if err := quick.Check(f, &quick.Config{MaxCount: 2000}); err != nil {
		t.Fatal(err)
	}
}

func TestEntry_HasFreshCitation(t *testing.T) {
	e := Rehydrate(RehydrateParams{
		Citations: []SourceCitation{{ChunkID: "c1", Stale: true}, {ChunkID: "c2", Stale: false}},
	})
	if !e.HasFreshCitation() {
		t.Fatal("expected a fresh citation")
	}
	stale := Rehydrate(RehydrateParams{
		Citations: []SourceCitation{{ChunkID: "c1", Stale: true}},
	})
	if stale.HasFreshCitation() {
		t.Fatal("expected no fresh citation when all stale")
	}
}
