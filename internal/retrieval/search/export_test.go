package search

// HybridSQLForTest exposes the unexported hybrid query to external (search_test)
// tests so the integration EXPLAIN gate can plan the ACTUAL hybrid CTE and assert
// both indexes (HNSW + GIN) are used, rather than a hand-written stand-in that can
// drift from production. Test-only: defined in a _test.go file so it is never part
// of the package's real public API.
const HybridSQLForTest = hybridSQL
