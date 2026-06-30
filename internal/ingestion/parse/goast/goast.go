// Package goast implements Level-2 AST-aware chunking for Go source using the
// standard library go/parser + go/ast (COMP-012, FR-005). It is the Go arm of the
// Ingestion Parser & Chunker dispatch.
//
// One top-level declaration becomes one Segment: the package clause, the import
// block, each const/var/type/struct/interface group, and each function or method.
// Functions and methods carry the symbol name, the package name, the receiver
// type (for methods) and the file's import paths so retrieval can ground a result
// in its structural context (FR-005, AC-013). A file with a syntax error yields a
// non-nil error so the dispatcher can fall back to Level-1 text chunking (AC-014);
// goast itself never panics on malformed input.
package goast

import (
	"go/ast"
	"go/parser"
	"go/token"
	"sort"
	"strconv"
	"strings"

	"github.com/adverax/codeatlas/internal/ingestion/chunk"
	"github.com/adverax/codeatlas/internal/ingestion/parse/astx"
)

// Parse turns Go source into structural segments. A syntax error is returned
// unwrapped so the caller can decide to fall back to text chunking (AC-014).
func Parse(src []byte) ([]astx.Segment, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "", src, parser.ParseComments)
	if err != nil {
		return nil, err
	}

	pkg := file.Name.Name
	imports := collectImports(file)
	importMeta := strings.Join(imports, "\n")

	baseMeta := func() map[string]string {
		m := map[string]string{astx.MetaPackageName: pkg}
		if importMeta != "" {
			m[astx.MetaImports] = importMeta
		}
		return m
	}

	var segs []astx.Segment

	// Package clause (with its doc comment, when present).
	if seg, ok := nodeSegment(fset, src, packageStart(file), file.Name.End(), chunk.TypeGoPackage, pkg, map[string]string{astx.MetaPackageName: pkg}); ok {
		segs = append(segs, seg)
	}

	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.GenDecl:
			segs = append(segs, genDeclSegments(fset, src, d, baseMeta)...)
		case *ast.FuncDecl:
			if seg, ok := funcSegment(fset, src, d, pkg, importMeta); ok {
				segs = append(segs, seg)
			}
		}
	}
	return segs, nil
}

// packageStart returns the position the package chunk should start at: the file's
// leading doc comment when present, else the package keyword.
func packageStart(file *ast.File) token.Pos {
	if file.Doc != nil {
		return file.Doc.Pos()
	}
	return file.Package
}

func collectImports(file *ast.File) []string {
	var imports []string
	for _, imp := range file.Imports {
		if imp.Path == nil {
			continue
		}
		p, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			p = imp.Path.Value
		}
		imports = append(imports, p)
	}
	sort.Strings(imports)
	return imports
}

func genDeclSegments(fset *token.FileSet, src []byte, d *ast.GenDecl, baseMeta func() map[string]string) []astx.Segment {
	switch d.Tok {
	case token.IMPORT:
		if seg, ok := nodeSegment(fset, src, declStart(d), d.End(), chunk.TypeGoImports, "imports", baseMeta()); ok {
			return []astx.Segment{seg}
		}
		return nil
	case token.CONST, token.VAR:
		typ := chunk.TypeGoConst
		sym := "const"
		if d.Tok == token.VAR {
			typ, sym = chunk.TypeGoVar, "var"
		}
		if name := firstValueName(d); name != "" {
			sym = name
		}
		if seg, ok := nodeSegment(fset, src, declStart(d), d.End(), typ, sym, baseMeta()); ok {
			return []astx.Segment{seg}
		}
		return nil
	case token.TYPE:
		var out []astx.Segment
		for _, spec := range d.Specs {
			ts, ok := spec.(*ast.TypeSpec)
			if !ok {
				continue
			}
			typ := chunk.TypeGoType
			switch ts.Type.(type) {
			case *ast.StructType:
				typ = chunk.TypeGoStruct
			case *ast.InterfaceType:
				typ = chunk.TypeGoInterface
			}
			// A single-spec type decl keeps the GenDecl's doc; multi-spec uses the
			// spec extent so each named type chunks independently.
			start := ts.Pos()
			if len(d.Specs) == 1 {
				start = declStart(d)
			} else if ts.Doc != nil {
				start = ts.Doc.Pos()
			}
			if seg, ok := nodeSegment(fset, src, start, ts.End(), typ, ts.Name.Name, baseMeta()); ok {
				out = append(out, seg)
			}
		}
		return out
	default:
		return nil
	}
}

func funcSegment(fset *token.FileSet, src []byte, d *ast.FuncDecl, pkg, importMeta string) (astx.Segment, bool) {
	meta := map[string]string{astx.MetaPackageName: pkg}
	if importMeta != "" {
		meta[astx.MetaImports] = importMeta
	}
	typ := chunk.TypeGoFunc
	if recv := receiverType(d); recv != "" {
		typ = chunk.TypeGoMethod
		meta[astx.MetaReceiverName] = recv
		meta[astx.MetaRelatedSymbols] = recv
	}
	return nodeSegment(fset, src, declStart(d), d.End(), typ, d.Name.Name, meta)
}

// receiverType returns the bare receiver type name of a method ("Foo" for
// (f *Foo) or (f Foo)), or "" for a plain function.
func receiverType(d *ast.FuncDecl) string {
	if d.Recv == nil || len(d.Recv.List) == 0 {
		return ""
	}
	return typeName(d.Recv.List[0].Type)
}

func typeName(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.StarExpr:
		return typeName(t.X)
	case *ast.Ident:
		return t.Name
	case *ast.IndexExpr: // generic receiver Foo[T]
		return typeName(t.X)
	case *ast.IndexListExpr: // generic receiver Foo[T, U]
		return typeName(t.X)
	case *ast.SelectorExpr:
		return t.Sel.Name
	default:
		return ""
	}
}

func firstValueName(d *ast.GenDecl) string {
	for _, spec := range d.Specs {
		vs, ok := spec.(*ast.ValueSpec)
		if !ok || len(vs.Names) == 0 {
			continue
		}
		return vs.Names[0].Name
	}
	return ""
}

// declStart returns the position a declaration chunk should start at, preferring
// its doc comment so the documentation travels with the symbol.
func declStart(d ast.Decl) token.Pos {
	switch v := d.(type) {
	case *ast.GenDecl:
		if v.Doc != nil {
			return v.Doc.Pos()
		}
		return v.Pos()
	case *ast.FuncDecl:
		if v.Doc != nil {
			return v.Doc.Pos()
		}
		return v.Pos()
	default:
		return d.Pos()
	}
}

// nodeSegment slices src[start:end] and stamps it with line numbers and metadata.
func nodeSegment(fset *token.FileSet, src []byte, start, end token.Pos, typ chunk.Type, symbol string, meta map[string]string) (astx.Segment, bool) {
	sp := fset.Position(start)
	ep := fset.Position(end)
	if sp.Offset < 0 || ep.Offset > len(src) || sp.Offset >= ep.Offset {
		return astx.Segment{}, false
	}
	content := strings.TrimRight(string(src[sp.Offset:ep.Offset]), "\n")
	if strings.TrimSpace(content) == "" {
		return astx.Segment{}, false
	}
	return astx.Segment{
		Type:      typ,
		Symbol:    symbol,
		StartLine: sp.Line,
		EndLine:   ep.Line,
		Content:   content,
		Metadata:  meta,
	}, true
}
