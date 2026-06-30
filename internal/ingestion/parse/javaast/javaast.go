// Package javaast implements a pragmatic, dependency-free structural parser for
// Java source (COMP-012, FR-005). There is no reputable pure-Go full Java AST
// library, and the card forbids a CGo/tree-sitter dependency, so this is a
// brace-aware structural splitter — robust enough to extract the boundaries the
// acceptance criteria need without pulling in a heavyweight toolchain.
//
// It tokenises the source into a "masked" form (string/char literals and
// comments blanked out, newlines preserved) so brace/paren matching and keyword
// detection operate on code only, then walks members at each nesting level to
// emit one Segment per class/interface/enum, method and constructor. Leading
// annotations are inspected for Spring stereotypes (@Controller, @RestController,
// @Service, @Repository, @Component, @Configuration at type level; @Scheduled,
// @EventListener at method level).
//
// Limitations (documented deliberately): it does not resolve types, generics
// bounds, or semantic scoping; deeply pathological brace nesting inside unusual
// constructs may be mis-split. On a structural inconsistency (unbalanced braces)
// Parse returns an error so the dispatcher falls back to Level-1 text chunking.
package javaast

import (
	"errors"
	"regexp"
	"strings"

	"github.com/adverax/codeatlas/internal/ingestion/chunk"
	"github.com/adverax/codeatlas/internal/ingestion/parse/astx"
)

// ErrUnbalanced signals the structural scanner could not match braces, which the
// dispatcher treats as a parse failure (fall back to text chunking).
var ErrUnbalanced = errors.New("javaast: unbalanced braces")

var (
	rePackage   = regexp.MustCompile(`(?m)^[ \t]*package\s+([\w.]+)\s*;`)
	reImports   = regexp.MustCompile(`(?ms)^[ \t]*import\s+[^;]+;`)
	reTypeDecl  = regexp.MustCompile(`\b(class|interface|enum)\s+(\w+)`)
	reMethodSig = regexp.MustCompile(`(\w+)\s*\(`)
	reTypeKw    = regexp.MustCompile(`\b(?:class|interface|enum)\b`)
)

// stereotypes maps a Java annotation simple-name to its Spring stereotype label.
var stereotypes = map[string]string{
	"Controller":     "controller",
	"RestController": "controller",
	"Service":        "service",
	"Repository":     "repository",
	"Component":      "component",
	"Configuration":  "configuration",
	"Scheduled":      "scheduled-job",
	"EventListener":  "event-listener",
}

// Parse turns Java source into structural segments. It returns ErrUnbalanced when
// the brace structure is inconsistent so the caller can fall back to text
// chunking.
func Parse(src []byte) ([]astx.Segment, error) {
	text := strings.ReplaceAll(string(src), "\r\n", "\n")
	masked := mask(text)
	lineStarts := lineStartOffsets(text)

	pkg := ""
	if m := rePackage.FindStringSubmatch(masked); m != nil {
		pkg = m[1]
	}

	var segs []astx.Segment

	// Imports: one segment spanning the first..last import statement.
	if locs := reImports.FindAllStringIndex(masked, -1); len(locs) > 0 {
		start, end := locs[0][0], locs[len(locs)-1][1]
		segs = append(segs, astx.Segment{
			Type:      chunk.TypeJavaImports,
			Symbol:    "imports",
			StartLine: lineOf(lineStarts, start),
			EndLine:   lineOf(lineStarts, end-1),
			Content:   strings.Trim(text[start:end], "\n"),
			Metadata:  metaPkg(pkg, nil),
		})
	}

	members, err := extractMembers(masked, text, lineStarts, 0, len(text), "", pkg)
	if err != nil {
		return nil, err
	}
	segs = append(segs, members...)
	return segs, nil
}

// extractMembers scans region [from,to) of masked for top-level members at the
// current nesting level, recursing into type bodies. enclosing is the name of the
// containing type ("" at file level) — used to tell a constructor from a method.
func extractMembers(masked, src string, lineStarts []int, from, to int, enclosing, pkg string) ([]astx.Segment, error) {
	var segs []astx.Segment
	i := from
	headerStart := -1
	paren := 0
	for i < to {
		c := masked[i]
		if headerStart == -1 && !isSpace(c) {
			headerStart = i
		}
		switch c {
		case '(':
			paren++
			i++
		case ')':
			if paren > 0 {
				paren--
			}
			i++
		case ';':
			if paren == 0 && headerStart != -1 {
				if seg, ok := declMember(masked, src, lineStarts, headerStart, i, enclosing, pkg); ok {
					segs = append(segs, seg)
				}
				headerStart = -1
			}
			i++
		case '{':
			if paren != 0 {
				i++
				continue
			}
			close := matchBrace(masked, i, to)
			if close < 0 {
				return nil, ErrUnbalanced
			}
			if headerStart == -1 {
				// Headerless block (static/instance initializer): skip it.
				i = close + 1
				continue
			}
			sub, err := blockMember(masked, src, lineStarts, headerStart, i, close, enclosing, pkg)
			if err != nil {
				return nil, err
			}
			segs = append(segs, sub...)
			i = close + 1
			headerStart = -1
		case '}':
			// Closing brace of the enclosing block: members done.
			return segs, nil
		default:
			i++
		}
	}
	return segs, nil
}

// blockMember handles a member whose header is [headerStart,open) and whose body
// is the braces [open,close]. It is either a nested type (recurse) or a
// method/constructor (leaf).
func blockMember(masked, src string, lineStarts []int, headerStart, open, close int, enclosing, pkg string) ([]astx.Segment, error) {
	header := masked[headerStart:open]
	content := strings.Trim(src[headerStart:close+1], "\n")
	startLine := lineOf(lineStarts, headerStart)
	endLine := lineOf(lineStarts, close)

	annotations, rest := splitHeader(header)

	if reTypeKw.MatchString(beforeBody(rest)) {
		m := reTypeDecl.FindStringSubmatch(rest)
		if m == nil {
			return nil, nil
		}
		kind, name := m[1], m[2]
		meta := metaPkg(pkg, map[string]string{astx.MetaClassName: name})
		if st := typeStereotype(annotations); st != "" {
			meta[astx.MetaStereotype] = st
		}
		seg := astx.Segment{
			Type:      typeKind(kind),
			Symbol:    name,
			StartLine: startLine,
			EndLine:   endLine,
			Content:   content,
			Metadata:  meta,
		}
		nested, err := extractMembers(masked, src, lineStarts, open+1, close, name, pkg)
		if err != nil {
			return nil, err
		}
		return append([]astx.Segment{seg}, nested...), nil
	}

	// Method or constructor: an identifier immediately before the first '('.
	name, ok := methodName(beforeBody(rest))
	if !ok {
		return nil, nil // initializer, annotation default, or unrecognised member
	}
	typ := chunk.TypeJavaMethod
	if name == enclosing {
		typ = chunk.TypeJavaConstructor
	}
	meta := metaPkg(pkg, map[string]string{astx.MetaClassName: enclosing, astx.MetaMethodName: name})
	if st := methodStereotype(annotations); st != "" {
		meta[astx.MetaStereotype] = st
	}
	return []astx.Segment{{
		Type:      typ,
		Symbol:    name,
		StartLine: startLine,
		EndLine:   endLine,
		Content:   content,
		Metadata:  meta,
	}}, nil
}

// declMember handles a ';'-terminated member: an abstract/interface method
// declaration (no body) is emitted; a field is ignored.
func declMember(masked, src string, lineStarts []int, start, semi int, enclosing, pkg string) (astx.Segment, bool) {
	header := masked[start:semi]
	annotations, rest := splitHeader(header)
	if strings.Contains(rest, "=") || reTypeKw.MatchString(rest) || !strings.Contains(rest, "(") {
		return astx.Segment{}, false // field, enum constant or nested type decl
	}
	name, ok := methodName(beforeBody(rest))
	if !ok {
		return astx.Segment{}, false
	}
	meta := metaPkg(pkg, map[string]string{astx.MetaClassName: enclosing, astx.MetaMethodName: name})
	if st := methodStereotype(annotations); st != "" {
		meta[astx.MetaStereotype] = st
	}
	return astx.Segment{
		Type:      chunk.TypeJavaMethod,
		Symbol:    name,
		StartLine: lineOf(lineStarts, start),
		EndLine:   lineOf(lineStarts, semi),
		Content:   strings.Trim(src[start:semi+1], "\n"),
		Metadata:  meta,
	}, true
}

// beforeBody returns the text up to its first '(' (the signature head) — used on
// the annotation-stripped header so the method/type name is found, not an
// annotation argument list.
func beforeBody(s string) string {
	if i := strings.IndexByte(s, '('); i >= 0 {
		return s[:i]
	}
	return s
}

// splitHeader strips the leading annotations (each "@Name" with its optional
// balanced "(...)") off a member header and returns their simple names plus the
// remaining modifiers+signature text. Operating on the masked header means string
// contents inside annotation arguments are already blanked, so the paren matching
// is purely structural.
func splitHeader(header string) (annotations []string, rest string) {
	i := 0
	for i < len(header) {
		for i < len(header) && isSpace(header[i]) {
			i++
		}
		if i >= len(header) || header[i] != '@' {
			break
		}
		j := i + 1
		for j < len(header) && (isIdentChar(header[j]) || header[j] == '.') {
			j++
		}
		annotations = append(annotations, simpleName(header[i+1:j]))
		// Skip an optional balanced argument list.
		k := j
		for k < len(header) && isSpace(header[k]) {
			k++
		}
		if k < len(header) && header[k] == '(' {
			depth := 0
			for k < len(header) {
				switch header[k] {
				case '(':
					depth++
				case ')':
					depth--
				}
				k++
				if depth == 0 {
					break
				}
			}
			i = k
		} else {
			i = j
		}
	}
	return annotations, header[i:]
}

func simpleName(s string) string {
	if i := strings.LastIndexByte(s, '.'); i >= 0 {
		return s[i+1:]
	}
	return s
}

func isIdentChar(c byte) bool {
	return c == '_' || c == '$' ||
		(c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

func methodName(head string) (string, bool) {
	// The method/constructor name is the identifier nearest the '(' in the full
	// header; head is the text before '(' so the last identifier is the name.
	m := reMethodSig.FindAllStringSubmatch(head+"(", -1)
	if len(m) == 0 {
		return "", false
	}
	name := m[len(m)-1][1]
	if name == "" || isKeyword(name) {
		return "", false
	}
	return name, true
}

func typeKind(kw string) chunk.Type {
	switch kw {
	case "interface":
		return chunk.TypeJavaInterface
	case "enum":
		return chunk.TypeJavaEnum
	default:
		return chunk.TypeJavaClass
	}
}

// typeStereotype returns the Spring stereotype of a type from its annotations.
func typeStereotype(annotations []string) string {
	for _, name := range annotations {
		switch name {
		case "Controller", "RestController", "Service", "Repository", "Component", "Configuration":
			return stereotypes[name]
		}
	}
	return ""
}

// methodStereotype returns the method-level Spring stereotype (@Scheduled,
// @EventListener).
func methodStereotype(annotations []string) string {
	for _, name := range annotations {
		switch name {
		case "Scheduled", "EventListener":
			return stereotypes[name]
		}
	}
	return ""
}

func metaPkg(pkg string, base map[string]string) map[string]string {
	if base == nil {
		base = map[string]string{}
	}
	if pkg != "" {
		base[astx.MetaPackageName] = pkg
	}
	return base
}

// matchBrace returns the index of the '}' matching the '{' at openIdx, scanning
// masked so braces inside strings/comments (already blanked) are not counted.
// Returns -1 when no match exists within [openIdx,limit).
func matchBrace(masked string, openIdx, limit int) int {
	depth := 0
	for i := openIdx; i < limit && i < len(masked); i++ {
		switch masked[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// mask returns a copy of src with the contents of string/char literals and
// comments replaced by spaces, preserving length and newlines so offsets and line
// numbers stay aligned with the original source.
func mask(src string) string {
	b := []byte(src)
	out := make([]byte, len(b))
	for i := range b {
		out[i] = b[i]
	}
	blank := func(from, to int) {
		for j := from; j < to && j < len(out); j++ {
			if out[j] != '\n' {
				out[j] = ' '
			}
		}
	}
	i := 0
	n := len(b)
	for i < n {
		switch {
		case i+1 < n && b[i] == '/' && b[i+1] == '/':
			j := i + 2
			for j < n && b[j] != '\n' {
				j++
			}
			blank(i, j)
			i = j
		case i+1 < n && b[i] == '/' && b[i+1] == '*':
			j := i + 2
			for j < n && !(j+1 < n && b[j] == '*' && b[j+1] == '/') {
				j++
			}
			end := j + 2
			if end > n {
				end = n
			}
			blank(i, end)
			i = end
		case i+2 < n && b[i] == '"' && b[i+1] == '"' && b[i+2] == '"':
			// Java 15+ text block """...""": find the closing """ and blank the
			// interior (preserving newlines/length so offsets stay aligned).
			// Must be checked before the single-'"' case below.
			j := i + 3
			found := false
			for j < n {
				if j+2 < n && b[j] == '"' && b[j+1] == '"' && b[j+2] == '"' {
					j += 3
					found = true
					break
				}
				j++
			}
			if found {
				blank(i+3, j-3) // blank interior; keep both """ delimiters
			} else {
				blank(i+3, n) // unterminated text block: blank to end
			}
			i = j
		case b[i] == '"' || b[i] == '\'':
			q := b[i]
			j := i + 1
			for j < n {
				if b[j] == '\\' {
					j += 2
					continue
				}
				if b[j] == q {
					j++
					break
				}
				if b[j] == '\n' {
					break
				}
				j++
			}
			blank(i+1, j-1) // keep the delimiters, blank the inside
			i = j
		default:
			i++
		}
	}
	return string(out)
}

func isSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }

var javaKeywords = map[string]bool{
	"if": true, "for": true, "while": true, "switch": true, "catch": true,
	"return": true, "new": true, "synchronized": true, "do": true, "else": true,
	"try": true, "throw": true, "super": true, "this": true,
}

func isKeyword(s string) bool { return javaKeywords[s] }

func lineStartOffsets(s string) []int {
	starts := []int{0}
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			starts = append(starts, i+1)
		}
	}
	return starts
}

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
