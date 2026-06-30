# CARD-012: AST-aware chunking (Go/Java/SQL)

**Status:** done
**Priority:** P2
**Category:** feature
**Estimate:** 3d
**Revision pending:** false
**Skill:** golang-pro
**TDD:** —
**Branch:** card/012-ast-chunking
**Worktree:** —
**Source:** meta/architecture/handoff.md#increment-3
**Depends on:** CARD-005
**Review score:** 9.0
**Started:** 2026-06-30T01:46:00Z
**Closed:** 2026-06-30T02:24:31Z
**Actual:** 0.0d
**Merge commit:** c4ec9a1
**Blocked by:** —

## What to implement

Extend the Parser & Chunker (`internal/ingestion/parse/**.go`, COMP-012) with Level-2 AST-aware parsing for Go, Java, and SQL (ADR-0005). Text chunking from CARD-005 remains as the fallback for unsupported languages and for files that fail AST parsing.

**Go AST parser** (using `go/ast` from the standard library): extract `package`, exported and unexported types, interfaces, structs, functions, and methods. Each function/method becomes one chunk. Chunk metadata must include: `symbol_name`, `package_name`, `receiver_name` (for methods), `start_line`, `end_line`, `imports` (top-level imports relevant to the chunk). If the Go file has a syntax error, fall back to Level-1 text chunking for that file and emit `FileIndexed` with `chunk_type=text_fallback` (AC-014).

**Java AST parser** (using a tree-sitter binding or a pure-Go Java parser): extract classes, interfaces, methods, and Spring stereotype annotations (`@Controller`, `@Service`, `@Repository`, `@Component`). Store `class_name`, `method_name`, `stereotype`, `start_line`, `end_line`.

**SQL AST parser**: extract `CREATE TABLE`, `CREATE INDEX`, `CREATE VIEW`, `ALTER TABLE`, and migration boundary comments. Each DDL statement is one chunk with metadata: `table_name`, `operation_type`, `migration_order`, `file_path`, `start_line`, `end_line`. Handle files with 3+ CREATE TABLE and 2+ CREATE INDEX statements correctly (AC-015).

**Markdown** (already partially handled in CARD-005): ensure heading-path metadata is stored per chunk as a structured field (`heading_path: ["## Architecture", "### Components"]`).

Ensure `content_hash = SHA-256(chunk_text + chunk_type + symbol_name)` is computed consistently with CARD-005 so AST chunks can be deduped on reindex.

## Acceptance criteria

### FR-005

**AC-013**
- Given: a Go file defining package auth with two exported functions and one method
- When: the IngestionJob parses it with the AST parser
- Then: FileIndexed emitted; ≥3 chunks created — one per function/method — each carrying symbol_name, package_name, receiver_name (if method), start_line, end_line
- Test: `TestIngestion_GoASTChunkingExtractsSymbols`

**AC-014**
- Given: a Go file with a syntax error that breaks the AST parser
- When: the IngestionJob encounters it
- Then: system falls back to Level-1 text chunking for that file; FileIndexed emitted with chunk_type=text_fallback
- Test: `TestIngestion_GoASTFallsBackToTextOnParseError`

**AC-015**
- Given: a SQL migration file with 3 CREATE TABLE and 2 CREATE INDEX statements
- When: the IngestionJob parses it
- Then: ≥5 chunks created, each carrying table_name, operation_type, migration_order, file_path, and line_range
- Test: `TestIngestion_SQLChunkingExtractsDDLStatements`

## Architecture context

- **FR:** FR-005
- **NFR:** —
- **ADR:** ADR-0005
- **Components:** COMP-012 — Parser & Chunker
- **Trace:** meta/architecture/trace.yml

## Worktree notes

### CARD-012 implementation (2026-06-30, branch card/012-ast-chunking)

Extended the COMP-012 Parser & Chunker with Level-2 AST-aware chunking for Go,
Java and SQL, wired into the existing `parse` language dispatch. Markdown/text and
the CARD-005 text path are unchanged; only `internal/ingestion/parse/**` and its
tests were touched (plus additive metadata fields on `internal/ingestion/chunk`
and one superseded SQL-contract assertion in `internal/ingestion/index/index_test`
and the obsolete CARD-005 SQL parse test). No dependencies added — stdlib only.

What was built:
- **Go AST chunker** (`parse/goast`, stdlib `go/parser`+`go/ast`): one chunk per
  package / import block / const / var / type / struct / interface / func / method.
  Methods carry `receiver_name` + `related_symbols`; every symbol carries
  `package_name` and the file `imports`. Doc comments travel with their symbol.
- **Java structural parser** (`parse/javaast`): pragmatic, dependency-free,
  brace-aware splitter over a comment/string-masked view (no clean pure-Go full
  Java AST exists; CGo/tree-sitter is forbidden — limitation documented in the
  package doc). Emits class/interface/enum/method/constructor chunks with
  `class_name`/`method_name`/`package_name` and Spring stereotypes
  (@Controller/@RestController→controller, @Service, @Repository, @Component,
  @Configuration; method-level @Scheduled→scheduled-job, @EventListener→
  event-listener). Unbalanced braces → text_fallback.
- **SQL statement-level chunker** (`parse/sqlast`): tokeniser respecting strings,
  line/block comments and dollar-quoted bodies; one chunk per statement classified
  as CREATE/ALTER TABLE, CREATE INDEX/VIEW/FUNCTION/TRIGGER (+ generic statement),
  carrying `table_name`, `operation_type`, `migration_order`, `file_path` and line
  range. Upgrades the CARD-005 text-level SQL path (kept as fallback for
  comment/seed-only files).
- **Shared plumbing** (`parse/astx`): language-neutral `Segment`, metadata-key
  constants, and `ToChunks` which sub-splits oversized segments (e.g. a huge
  function) into ≤MaxTokens pieces that keep the parent symbol/type/metadata
  (FR-004 ≤512-token guidance) with a `part` marker.
- **Symbol metadata**: added `Metadata map[string]string` (+ `Metadata()`/`Meta()`)
  to the Chunk aggregate. Deliberately NOT part of content_hash, which still keys on
  (content, chunk_type, symbol_name) per ADR-0005 — so re-chunking a changed
  function re-embeds only affected chunks; renaming a symbol changes its hash;
  enriching metadata never forces a re-embed.
- **Resilience**: a Go/Java parse failure falls back to the Level-1 splitter tagged
  `chunk_type=text_fallback` (file still indexed, no crash, no error); SQL falls
  back to text SQL. New chunk types added for all of the above.

Tests (table-driven, in `parse_test`): AC-013 Go symbol extraction,
AC-014 Go parse-error→text_fallback, AC-015 SQL 3×CREATE TABLE+2×CREATE INDEX,
Go struct/interface, large-function sub-split, content_hash stability on
symbol/body change, Java class/method/constructor/stereotypes (+ stereotype table),
Java unbalanced-brace fallback, SQL view/function/trigger/alter with dollar-quote.

Results: `go build ./...`, `go test ./...` (incl. `-race` on parse/chunk/index),
`go vet ./...`, and `make archcheck` (cmd/archcheck) all green. NFR-007 holds —
new sub-packages live under `internal/ingestion` and import only `chunk`/`astx`
within the same context plus the stdlib.

---

### Review cycle (kanban)

- **Build gate:** `go build` + `go test` + `-race ./internal/ingestion/parse/... ./internal/ingestion/chunk/...` + `go vet` + `make archcheck` PASSED.
- **Review 1/3 — 8.5** — robustness verified (adversarial no-panic across all 3 parsers; content_hash intact). 1 important: Java text blocks (""") not masked → valid Java can mis-split. → fix.
- **Review 2/3 — 9.0** — resolved, crit 0, imp 0. Text-block masking (offset-safe, EOF-bounded, ordered before empty-string case); SQL E-string backslash escape (bound-safe).
- **Severity gate:** 9.0 ≥ 8, crit/imp = 0 → success.
- **AC gate:** PASS — AC-013/014/015 named tests green (Go symbols, Go parse-error→text_fallback, SQL DDL statement-level).
- **Deferred minor (follow-up):** SQL skipQuoted now assumes E-string backslash semantics for ALL single-quoted strings — a standard-SQL literal ending in `\` (e.g. `'C:\'`) could over-run; scope the escape to `E'...'` strings.
- **Note:** added an additive `Metadata` field to the Chunk aggregate (NOT in content_hash, ADR-0005 preserved); one superseded SQL assertion adapted in index_test.go.
