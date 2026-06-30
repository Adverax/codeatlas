// Package sqlast implements Level-2 statement-level chunking for SQL migrations
// (COMP-012, FR-005, AC-015). It upgrades the Level-1 text SQL splitter from
// CARD-005 to one-chunk-per-DDL-statement with rich object metadata.
//
// The scanner is dependency-free: it walks the source tracking string literals,
// line/block comments and dollar-quoted bodies (so a ';' inside a function body
// does not split the statement), emits one Segment per top-level statement, and
// classifies CREATE TABLE / ALTER TABLE / CREATE INDEX / CREATE VIEW / CREATE
// FUNCTION / CREATE TRIGGER, extracting the object name. Each Segment carries
// table_name, operation_type and migration_order so reindex dedup and retrieval
// can key on the SQL object (ADR-0005).
package sqlast

import (
	"path"
	"regexp"
	"strings"

	"github.com/adverax/codeatlas/internal/ingestion/chunk"
	"github.com/adverax/codeatlas/internal/ingestion/parse/astx"
)

// Parse splits SQL source into per-statement segments. filePath supplies the
// migration_order (leading numeric prefix of the file name). It never returns an
// error today — malformed SQL still tokenises into best-effort statements — but
// the signature matches the other parsers so the dispatcher treats it uniformly.
func Parse(src []byte, filePath string) ([]astx.Segment, error) {
	text := strings.ReplaceAll(string(src), "\r\n", "\n")
	order := migrationOrder(filePath)
	lineStarts := lineStartOffsets(text)

	var segs []astx.Segment
	for _, span := range splitStatements(text) {
		raw := text[span.start:span.end]
		if strings.TrimSpace(stripLeadingComments(raw)) == "" {
			continue
		}
		seg := classify(raw)
		seg.StartLine = lineOf(lineStarts, span.start)
		seg.EndLine = lineOf(lineStarts, span.end-1)
		seg.Content = strings.Trim(raw, "\n")
		if seg.Metadata == nil {
			seg.Metadata = map[string]string{}
		}
		if order != "" {
			seg.Metadata[astx.MetaMigrationOrder] = order
		}
		if strings.TrimSpace(seg.Content) == "" {
			continue
		}
		segs = append(segs, seg)
	}
	return segs, nil
}

type span struct{ start, end int }

// splitStatements returns the [start,end) byte spans of top-level statements,
// terminated by ';' outside any string/comment/dollar-quote. A trailing
// unterminated statement is emitted as its own span.
func splitStatements(s string) []span {
	var spans []span
	start := 0
	i := 0
	n := len(s)
	for i < n {
		switch {
		case strings.HasPrefix(s[i:], "--"):
			i = skipLineComment(s, i)
		case strings.HasPrefix(s[i:], "/*"):
			i = skipBlockComment(s, i)
		case s[i] == '\'':
			i = skipQuoted(s, i, '\'')
		case s[i] == '"':
			i = skipQuoted(s, i, '"')
		case s[i] == '$':
			if tag, ok := dollarTag(s, i); ok {
				i = skipDollar(s, i, tag)
				continue
			}
			i++
		case s[i] == ';':
			spans = append(spans, span{start: start, end: i + 1})
			i++
			start = i
		default:
			i++
		}
	}
	if start < n && strings.TrimSpace(s[start:n]) != "" {
		spans = append(spans, span{start: start, end: n})
	}
	return spans
}

func skipLineComment(s string, i int) int {
	for i < len(s) && s[i] != '\n' {
		i++
	}
	return i
}

func skipBlockComment(s string, i int) int {
	i += 2
	for i < len(s) {
		if strings.HasPrefix(s[i:], "*/") {
			return i + 2
		}
		i++
	}
	return len(s)
}

func skipQuoted(s string, i int, q byte) int {
	i++ // opening quote
	for i < len(s) {
		if q == '\'' && s[i] == '\\' {
			// Backslash escape inside single-quoted strings (e.g. Postgres
			// E-strings: E'it\'s'). Treat \<char> as a single escaped unit so
			// the quote after the backslash is not mistaken for the closing
			// delimiter.
			i += 2
			continue
		}
		if s[i] == q {
			// SQL doubles a quote to escape it.
			if i+1 < len(s) && s[i+1] == q {
				i += 2
				continue
			}
			return i + 1
		}
		i++
	}
	return len(s)
}

var dollarTagRE = regexp.MustCompile(`^\$[A-Za-z_]*\$`)

// dollarTag reports whether position i begins a dollar-quote tag ($$ or $tag$).
func dollarTag(s string, i int) (string, bool) {
	m := dollarTagRE.FindString(s[i:])
	if m == "" {
		return "", false
	}
	return m, true
}

func skipDollar(s string, i int, tag string) int {
	i += len(tag)
	idx := strings.Index(s[i:], tag)
	if idx < 0 {
		return len(s)
	}
	return i + idx + len(tag)
}

var (
	reCreateTable = regexp.MustCompile(`(?is)^\s*CREATE\s+(?:GLOBAL\s+|LOCAL\s+|TEMP\s+|TEMPORARY\s+|UNLOGGED\s+)*TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?` + objNameSub)
	reAlterTable  = regexp.MustCompile(`(?is)^\s*ALTER\s+TABLE\s+(?:IF\s+EXISTS\s+)?(?:ONLY\s+)?` + objNameSub)
	reCreateIndex = regexp.MustCompile(`(?is)^\s*CREATE\s+(?:UNIQUE\s+)?INDEX\s+(?:CONCURRENTLY\s+)?(?:IF\s+NOT\s+EXISTS\s+)?` + objNameSub)
	reIndexOn     = regexp.MustCompile(`(?is)\bON\s+` + objNameSub)
	reCreateView  = regexp.MustCompile(`(?is)^\s*CREATE\s+(?:OR\s+REPLACE\s+)?(?:MATERIALIZED\s+)?VIEW\s+(?:IF\s+NOT\s+EXISTS\s+)?` + objNameSub)
	reCreateFunc  = regexp.MustCompile(`(?is)^\s*CREATE\s+(?:OR\s+REPLACE\s+)?FUNCTION\s+` + objNameSub)
	reCreateProc  = regexp.MustCompile(`(?is)^\s*CREATE\s+(?:OR\s+REPLACE\s+)?PROCEDURE\s+` + objNameSub)
	reCreateTrig  = regexp.MustCompile(`(?is)^\s*CREATE\s+(?:OR\s+REPLACE\s+)?(?:CONSTRAINT\s+)?TRIGGER\s+` + objNameSub)
)

// objNameSub matches a (optionally schema-qualified, optionally quoted) object name.
const objNameSub = `(?P<name>"?[A-Za-z_][\w$]*"?(?:\.\s*"?[A-Za-z_][\w$]*"?)?)`

// classify identifies the DDL kind of a statement and extracts its object name.
func classify(stmt string) astx.Segment {
	leading := stripLeadingComments(stmt)
	meta := map[string]string{}
	set := func(op, typ chunk.Type, name string) astx.Segment {
		name = cleanName(name)
		meta[astx.MetaOperationType] = string(op)
		if name != "" {
			meta[astx.MetaTableName] = name
		}
		return astx.Segment{Type: typ, Symbol: name, Metadata: meta}
	}

	if m := reCreateTable.FindStringSubmatch(leading); m != nil {
		return set("CREATE_TABLE", chunk.TypeSQLCreateTable, m[1])
	}
	if m := reAlterTable.FindStringSubmatch(leading); m != nil {
		return set("ALTER_TABLE", chunk.TypeSQLAlterTable, m[1])
	}
	if m := reCreateIndex.FindStringSubmatch(leading); m != nil {
		seg := set("CREATE_INDEX", chunk.TypeSQLCreateIndex, m[1])
		// Prefer the indexed table as table_name; keep the index name as the symbol.
		if on := reIndexOn.FindStringSubmatch(leading); on != nil {
			seg.Metadata[astx.MetaTableName] = cleanName(on[1])
		}
		return seg
	}
	if m := reCreateView.FindStringSubmatch(leading); m != nil {
		return set("CREATE_VIEW", chunk.TypeSQLCreateView, m[1])
	}
	if m := reCreateFunc.FindStringSubmatch(leading); m != nil {
		return set("CREATE_FUNCTION", chunk.TypeSQLCreateFunction, m[1])
	}
	if m := reCreateProc.FindStringSubmatch(leading); m != nil {
		return set("CREATE_PROCEDURE", chunk.TypeSQLCreateFunction, m[1])
	}
	if m := reCreateTrig.FindStringSubmatch(leading); m != nil {
		return set("CREATE_TRIGGER", chunk.TypeSQLCreateTrigger, m[1])
	}
	meta[astx.MetaOperationType] = "STATEMENT"
	return astx.Segment{Type: chunk.TypeSQLStatement, Symbol: firstKeyword(leading), Metadata: meta}
}

// cleanName strips quotes and the schema qualifier from an object name, lowering
// nothing (SQL identifiers are case-significant when quoted; we keep as written).
func cleanName(name string) string {
	name = strings.TrimSpace(name)
	name = strings.ReplaceAll(name, `"`, "")
	name = strings.ReplaceAll(name, " ", "")
	if i := strings.LastIndex(name, "."); i >= 0 {
		name = name[i+1:]
	}
	return name
}

var firstWordRE = regexp.MustCompile(`(?s)^\s*([A-Za-z]+)`)

func firstKeyword(stmt string) string {
	if m := firstWordRE.FindStringSubmatch(stmt); m != nil {
		return strings.ToLower(m[1])
	}
	return "statement"
}

// stripLeadingComments removes leading line/block comments and whitespace so a
// statement preceded by a "-- migration boundary" comment still classifies on its
// first SQL keyword.
func stripLeadingComments(s string) string {
	for {
		t := strings.TrimLeft(s, " \t\n")
		switch {
		case strings.HasPrefix(t, "--"):
			if nl := strings.IndexByte(t, '\n'); nl >= 0 {
				s = t[nl+1:]
				continue
			}
			return ""
		case strings.HasPrefix(t, "/*"):
			if end := strings.Index(t, "*/"); end >= 0 {
				s = t[end+2:]
				continue
			}
			return ""
		default:
			return t
		}
	}
}

func lineStartOffsets(s string) []int {
	starts := []int{0}
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			starts = append(starts, i+1)
		}
	}
	return starts
}

// lineOf returns the 1-based line number containing byte offset off.
func lineOf(starts []int, off int) int {
	if off < 0 {
		off = 0
	}
	lo, hi := 0, len(starts)-1
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if starts[mid] <= off {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return lo + 1
}

var migrationOrderRE = regexp.MustCompile(`^(\d+)`)

// migrationOrder extracts the leading numeric prefix of a SQL filename (e.g.
// "0005_chunks.sql" → "0005"), the migration-order metadata (FR-005, AC-015).
func migrationOrder(filePath string) string {
	base := path.Base(filePath)
	if m := migrationOrderRE.FindStringSubmatch(base); m != nil {
		return m[1]
	}
	return ""
}
