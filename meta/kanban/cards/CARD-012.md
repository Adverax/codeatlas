# CARD-012: AST-aware chunking (Go/Java/SQL)

**Status:** in_progress
**Priority:** P2
**Category:** feature
**Estimate:** 3d
**Revision pending:** false
**Skill:** golang-pro
**TDD:** —
**Branch:** card/012-ast-chunking
**Worktree:** ../codeatlas-card-012
**Source:** meta/architecture/handoff.md#increment-3
**Depends on:** CARD-005
**Review score:** —
**Started:** 2026-06-30T01:46:00Z
**Closed:** —
**Actual:** —
**Merge commit:** —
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

—
