package query

import (
	"fmt"
	"strings"

	"github.com/adverax/codeatlas/internal/retrieval/modes"
	"github.com/adverax/codeatlas/internal/retrieval/search"
)

// applyModeShaping post-processes a freshly generated answer for the specialized
// CARD-013 modes, deterministically enforcing the ABSENCE-evidence acceptance
// criteria that an LLM cannot be trusted to satisfy on its own:
//
//   - risk mode (FR-009): when no test-file chunk was retrieved for the module, a
//     "missing tests" risk is guaranteed, citing the module directory (AC-026); this
//     also ensures the >=2-risks-with-evidence expectation of AC-025 holds even if
//     the model surfaced only one;
//   - onboarding mode (FR-010): when no README/setup-doc chunk was retrieved, an
//     explicit "no setup docs — ask the team" note is guaranteed and no setup steps
//     are fabricated (AC-029).
//
// It is a no-op for the standard mode, for the insufficient-evidence path (nothing
// to ground against), and when no chunk was retrieved (no module to cite).
func applyModeShaping(mode modes.Mode, a *Answer, chunks []search.ChunkHit) {
	if a == nil || a.InsufficientEvidence || len(chunks) == 0 {
		return
	}
	switch mode {
	case modes.ModeRisk:
		ensureMissingTestsRisk(a, chunks)
	case modes.ModeOnboarding:
		ensureSetupDocsNote(a, chunks)
	}
}

// ensureMissingTestsRisk adds a "missing tests" risk (AC-026) when the retrieved
// chunks contain no test file. The evidence is the module directory derived from
// the chunks' common path prefix, provenance-stamped from the first chunk. It is a
// no-op when tests are present or the answer already states the risk.
//
// The injected statement is scoped to retrieval absence, not an absolute claim
// about the module: tests may exist but may not have been surfaced by the
// TopK/similarity-bounded search.
func ensureMissingTestsRisk(a *Answer, chunks []search.ChunkHit) {
	if modes.HasTestFile(chunks) || answerMentions(a,
		"missing test", "no test", "test coverage", "lacks test", "without test", "untested",
	) {
		return
	}
	dir := modes.ModuleDir(chunks)
	if dir == "" {
		return
	}
	cite := dirCitation(dir, chunks)
	statement := fmt.Sprintf(
		"No test files were surfaced in the indexed sources for %q; test coverage could not be confirmed from the retrieved context.",
		dir,
	)
	prependFact(a, Fact{Statement: statement, Citations: []Citation{cite}}, cite)
}

// ensureSetupDocsNote adds an explicit "no setup documentation" onboarding note
// (AC-029) when the retrieved chunks contain no README/docker-compose/Makefile/docs
// entry-point. It directs the reader to the team instead of fabricating setup
// steps. The evidence is the repository directory derived from the chunks. It is a
// no-op when setup docs are present or the answer already notes their absence.
func ensureSetupDocsNote(a *Answer, chunks []search.ChunkHit) {
	if modes.HasSetupDoc(chunks) || answerMentions(a, "no readme", "no setup", "setup documentation") {
		return
	}
	dir := modes.ModuleDir(chunks)
	if dir == "" {
		return
	}
	cite := dirCitation(dir, chunks)
	statement := "No README or setup documentation was found in the indexed sources. " +
		"Do not assume build/run commands; ask the team how to build, run, and configure the project, " +
		"who owns each service, and where the setup docs live."
	prependFact(a, Fact{Statement: statement, Citations: []Citation{cite}}, cite)
}

// answerMentions reports whether any fact statement already contains one of the
// given (lower-cased) needles, so an injected note never duplicates the model's own
// wording.
func answerMentions(a *Answer, needles ...string) bool {
	for _, f := range a.Facts {
		s := strings.ToLower(f.Statement)
		for _, n := range needles {
			if strings.Contains(s, n) {
				return true
			}
		}
	}
	return false
}

// dirCitation builds a directory-scoped citation for an absence-of-evidence claim,
// carrying the snapshot/commit provenance of the first retrieved chunk so the
// citation is traceable to the indexed snapshot. Line numbers are zero (a directory
// has no line range).
//
// ChunkID is deliberately left empty: this citation names a directory (FilePath),
// not a specific file chunk. Borrowing chunks[0].ChunkID would let a client resolve
// it to the wrong file and would also defeat prependFact's FilePath+ChunkID dedup
// (the injected citation would collide with an existing per-file citation).
func dirCitation(dir string, chunks []search.ChunkHit) Citation {
	c := Citation{FilePath: dir}
	if len(chunks) > 0 {
		c.SnapshotID = chunks[0].SnapshotID
		c.CommitHash = chunks[0].CommitHash
		// ChunkID intentionally omitted: this is a directory citation, not a chunk.
	}
	return c
}

// prependFact inserts f at the front of the answer's Facts (specialized findings
// lead the answer), records its citation in the de-duplicated Citations union
// (INV-009), and reflects it in the rendered Text so the human-readable answer and
// the structured facts stay consistent.
//
// The injected bullet is inserted immediately after the "Facts:" header line in
// a.Text (not above it) so the rendered text layout remains well-formed.
func prependFact(a *Answer, f Fact, cite Citation) {
	a.Facts = append([]Fact{f}, a.Facts...)

	exists := false
	for _, c := range a.Citations {
		if c.FilePath == cite.FilePath && c.ChunkID == cite.ChunkID {
			exists = true
			break
		}
	}
	if !exists {
		a.Citations = append([]Citation{cite}, a.Citations...)
	}

	marker := cite.FilePath
	bullet := fmt.Sprintf("- %s [%s]\n", f.Statement, marker)
	const factsHeader = "Facts:\n"
	if idx := strings.Index(a.Text, factsHeader); idx >= 0 {
		// Insert the new bullet immediately after the "Facts:" header line so the
		// rendered layout stays well-formed (header → bullets, not bullet → header → bullets).
		insertAt := idx + len(factsHeader)
		a.Text = a.Text[:insertAt] + bullet + a.Text[insertAt:]
	} else {
		// No "Facts:" header found — prepend at the top as a safe fallback.
		a.Text = bullet + a.Text
	}
}
