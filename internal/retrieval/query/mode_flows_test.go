package query

import (
	"strings"
	"testing"

	"github.com/adverax/codeatlas/internal/retrieval/search"
)

// --- helpers -----------------------------------------------------------------

func chunksNoTest() []search.ChunkHit {
	return []search.ChunkHit{
		{ChunkID: "c1", FilePath: "internal/payments/service.go", SnapshotID: "snap-1", CommitHash: "abc"},
		{ChunkID: "c2", FilePath: "internal/payments/handler.go", SnapshotID: "snap-1", CommitHash: "abc"},
	}
}

func chunksWithTest() []search.ChunkHit {
	return []search.ChunkHit{
		{ChunkID: "c1", FilePath: "internal/payments/service.go"},
		{ChunkID: "c2", FilePath: "internal/payments/service_test.go"},
	}
}

// --- Fix 1: reworded risk statement ------------------------------------------

// TestEnsureMissingTestsRisk_Wording verifies that the injected risk statement is
// scoped to retrieval absence, not an absolute claim about the module (AC-026).
func TestEnsureMissingTestsRisk_Wording(t *testing.T) {
	a := &Answer{
		Text:  "Facts:\n- some other risk [c1]\n",
		Facts: []Fact{{Statement: "some other risk", Citations: []Citation{{ChunkID: "c1"}}}},
	}
	ensureMissingTestsRisk(a, chunksNoTest())

	if len(a.Facts) == 0 {
		t.Fatal("expected injected fact; got none")
	}
	stmt := a.Facts[0].Statement
	// Must NOT claim behavior is unverified as an absolute fact.
	if strings.Contains(stmt, "behavior is unverified") {
		t.Errorf("statement over-asserts absolute fact: %q", stmt)
	}
	if strings.Contains(stmt, "regressions can ship undetected") {
		t.Errorf("statement over-asserts absolute fact: %q", stmt)
	}
	// Must scope the claim to the retrieved evidence.
	if !strings.Contains(stmt, "indexed sources") {
		t.Errorf("statement does not mention indexed sources: %q", stmt)
	}
	if !strings.Contains(stmt, "could not be confirmed") {
		t.Errorf("statement does not scope claim to retrieval: %q", stmt)
	}
}

// TestEnsureMissingTestsRisk_NoopWhenTestsPresent verifies the function is a
// no-op when a test file chunk is present in the retrieved set.
func TestEnsureMissingTestsRisk_NoopWhenTestsPresent(t *testing.T) {
	a := &Answer{Text: "Facts:\n"}
	ensureMissingTestsRisk(a, chunksWithTest())
	if len(a.Facts) != 0 {
		t.Errorf("expected no injected fact when test file is present; got %d", len(a.Facts))
	}
}

// --- Fix 3: dirCitation ChunkID must be empty --------------------------------

// TestDirCitation_EmptyChunkID verifies that a directory citation does not
// borrow the first chunk's ChunkID — it must carry an empty ChunkID so a client
// cannot resolve it to a specific file, and prependFact's dedup works correctly.
func TestDirCitation_EmptyChunkID(t *testing.T) {
	chunks := chunksNoTest()
	cite := dirCitation("internal/payments", chunks)

	if cite.ChunkID != "" {
		t.Errorf("dirCitation.ChunkID = %q; want empty (it is a directory, not a chunk)", cite.ChunkID)
	}
	if cite.FilePath != "internal/payments" {
		t.Errorf("dirCitation.FilePath = %q; want %q", cite.FilePath, "internal/payments")
	}
	// Provenance from the first chunk must still be carried.
	if cite.SnapshotID != chunks[0].SnapshotID {
		t.Errorf("dirCitation.SnapshotID = %q; want %q", cite.SnapshotID, chunks[0].SnapshotID)
	}
	if cite.CommitHash != chunks[0].CommitHash {
		t.Errorf("dirCitation.CommitHash = %q; want %q", cite.CommitHash, chunks[0].CommitHash)
	}
}

// TestDirCitation_DedupsCorrectly verifies that when a directory citation is
// prepended and there is already a citation with the same FilePath and empty
// ChunkID, prependFact does not add a duplicate.
func TestDirCitation_DedupsCorrectly(t *testing.T) {
	dir := "internal/payments"
	existing := Citation{FilePath: dir, ChunkID: ""}
	a := &Answer{
		Text:      "Facts:\n",
		Citations: []Citation{existing},
	}
	cite := Citation{FilePath: dir, ChunkID: ""}
	f := Fact{Statement: "some risk", Citations: []Citation{cite}}
	prependFact(a, f, cite)

	// The existing dir citation must not be duplicated.
	count := 0
	for _, c := range a.Citations {
		if c.FilePath == dir && c.ChunkID == "" {
			count++
		}
	}
	if count != 1 {
		t.Errorf("expected exactly 1 dir citation after dedup; got %d", count)
	}
}

// --- Fix 4: broadened answerMentions needles ---------------------------------

// TestAnswerMentions_BroadenedNeedles verifies that the dedup guard fires for
// LLM risk wordings beyond "missing test"/"no test".
func TestAnswerMentions_BroadenedNeedles(t *testing.T) {
	cases := []struct {
		stmt string
		want bool
	}{
		{"Missing test files in this module", true},
		{"No test files found", true},
		{"Test coverage is insufficient", true},
		{"This module lacks test coverage", true},
		{"Without test files the behavior is unknown", true},
		{"The path is completely untested", true},
		{"The service handles billing logic", false},
	}
	for _, tc := range cases {
		a := &Answer{Facts: []Fact{{Statement: tc.stmt}}}
		got := answerMentions(a, "missing test", "no test", "test coverage", "lacks test", "without test", "untested")
		if got != tc.want {
			t.Errorf("answerMentions(%q) = %v; want %v", tc.stmt, got, tc.want)
		}
	}
}

// TestEnsureMissingTestsRisk_DedupsOnBroadNeedles verifies that ensureMissingTestsRisk
// is a no-op when the answer already covers test coverage via a broader wording.
func TestEnsureMissingTestsRisk_DedupsOnBroadNeedles(t *testing.T) {
	wordings := []string{
		"Lacks test coverage across the module",
		"Without test files, behavior cannot be verified",
		"This module is completely untested",
	}
	for _, w := range wordings {
		a := &Answer{
			Text:  "Facts:\n- " + w + "\n",
			Facts: []Fact{{Statement: w}},
		}
		ensureMissingTestsRisk(a, chunksNoTest())
		if len(a.Facts) != 1 {
			t.Errorf("wording %q: expected no injected fact (dedup); got %d facts", w, len(a.Facts))
		}
	}
}

// --- Fix 5: prependFact text layout ------------------------------------------

// TestPrependFact_InsertsUnderHeader verifies that the injected bullet lands
// immediately after the "Facts:" header, not above it.
func TestPrependFact_InsertsUnderHeader(t *testing.T) {
	a := &Answer{
		Text:  "Facts:\n- existing [c1]\n",
		Facts: []Fact{{Statement: "existing", Citations: []Citation{{ChunkID: "c1"}}}},
	}
	cite := Citation{FilePath: "internal/payments"}
	f := Fact{Statement: "injected risk", Citations: []Citation{cite}}
	prependFact(a, f, cite)

	// The text must begin with "Facts:\n".
	if !strings.HasPrefix(a.Text, "Facts:\n") {
		t.Errorf("rendered text does not start with 'Facts:\\n':\n%s", a.Text)
	}
	// The injected bullet must appear before the existing bullet.
	injectedIdx := strings.Index(a.Text, "- injected risk")
	existingIdx := strings.Index(a.Text, "- existing")
	if injectedIdx < 0 {
		t.Fatalf("injected bullet not found in text: %s", a.Text)
	}
	if existingIdx < 0 {
		t.Fatalf("existing bullet not found in text: %s", a.Text)
	}
	if injectedIdx >= existingIdx {
		t.Errorf("injected bullet (%d) must precede existing bullet (%d):\n%s", injectedIdx, existingIdx, a.Text)
	}
}

// TestPrependFact_NoHeaderFallback verifies that when the text has no "Facts:"
// header, prependFact prepends the bullet at the top without panicking.
func TestPrependFact_NoHeaderFallback(t *testing.T) {
	a := &Answer{Text: "some existing text"}
	cite := Citation{FilePath: "internal/payments"}
	f := Fact{Statement: "injected", Citations: []Citation{cite}}
	prependFact(a, f, cite)

	if !strings.HasPrefix(a.Text, "- injected") {
		t.Errorf("fallback should prepend bullet at top; got: %s", a.Text)
	}
}

// TestPrependFact_FactsSliceLeads verifies that the injected Fact is prepended
// at index 0 of a.Facts regardless of existing Facts.
func TestPrependFact_FactsSliceLeads(t *testing.T) {
	a := &Answer{
		Text:  "Facts:\n- existing [c1]\n",
		Facts: []Fact{{Statement: "existing"}},
	}
	cite := Citation{FilePath: "internal/payments"}
	f := Fact{Statement: "injected"}
	prependFact(a, f, cite)

	if a.Facts[0].Statement != "injected" {
		t.Errorf("Facts[0].Statement = %q; want %q", a.Facts[0].Statement, "injected")
	}
}

// --- Integration: full ensureMissingTestsRisk pipeline -----------------------

// TestEnsureMissingTestsRisk_FullPipeline exercises the whole applyModeShaping →
// ensureMissingTestsRisk path and checks the text layout, wording, and citation.
func TestEnsureMissingTestsRisk_FullPipeline(t *testing.T) {
	a := &Answer{
		Text:  "Facts:\n- something [c1]\n",
		Facts: []Fact{{Statement: "something", Citations: []Citation{{ChunkID: "c1"}}}},
		Citations: []Citation{{ChunkID: "c1", FilePath: "internal/payments/service.go"}},
	}
	chunks := chunksNoTest()
	ensureMissingTestsRisk(a, chunks)

	// Text must still be well-formed (Facts: header first).
	if !strings.HasPrefix(a.Text, "Facts:\n") {
		t.Errorf("text layout broken; got:\n%s", a.Text)
	}
	// Injected fact must lead.
	if len(a.Facts) < 2 {
		t.Fatalf("expected at least 2 facts; got %d", len(a.Facts))
	}
	stmt := a.Facts[0].Statement
	if !strings.Contains(stmt, "indexed sources") {
		t.Errorf("injected statement missing evidence scoping: %q", stmt)
	}
	// Citation for the directory must have empty ChunkID.
	if len(a.Facts[0].Citations) == 0 {
		t.Fatal("injected fact has no citations")
	}
	if a.Facts[0].Citations[0].ChunkID != "" {
		t.Errorf("dir citation ChunkID = %q; want empty", a.Facts[0].Citations[0].ChunkID)
	}
}
