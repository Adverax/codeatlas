package index

import (
	"strings"
	"testing"

	"github.com/adverax/codeatlas/internal/ingestion/job"
)

// TestFileHash_MatchesOrchestrator pins the FR-014 coupling (F-005): the indexer's
// file-level content_hash (index.fileHash, stored on the per-file outcome row) and
// the orchestrator's incremental-delta hash (job.FileContentHash, used to detect an
// unchanged file) are independent SHA-256 implementations that MUST agree for every
// input. If they ever diverge, unchanged-file detection silently breaks and every
// file is re-chunked. This test fails loudly the moment either side changes.
func TestFileHash_MatchesOrchestrator(t *testing.T) {
	inputs := [][]byte{
		nil,
		{},
		[]byte(""),
		[]byte("a"),
		[]byte("package main\nfunc main() {}\n"),
		[]byte("line1\nline2\nline3\n"),
		[]byte("unicode: ☃ — π — 漢字"),
		[]byte(strings.Repeat("x", 10000)),
		{0x00, 0x01, 0x02, 0xff, 0xfe}, // arbitrary binary bytes
	}
	for i, in := range inputs {
		if got, want := fileHash(in), job.FileContentHash(in); got != want {
			t.Errorf("input %d: index.fileHash=%q != job.FileContentHash=%q", i, got, want)
		}
	}
}
