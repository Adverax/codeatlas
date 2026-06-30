package parse_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/adverax/codeatlas/internal/ingestion/chunk"
	"github.com/adverax/codeatlas/internal/ingestion/parse"
	"github.com/adverax/codeatlas/internal/ingestion/parse/astx"
)

// findByType returns all chunks of the given type.
func findByType(chunks []chunk.Chunk, t chunk.Type) []chunk.Chunk {
	var out []chunk.Chunk
	for _, c := range chunks {
		if c.Type() == t {
			out = append(out, c)
		}
	}
	return out
}

func findBySymbol(chunks []chunk.Chunk, sym string) *chunk.Chunk {
	for i := range chunks {
		if chunks[i].SymbolName() == sym {
			return &chunks[i]
		}
	}
	return nil
}

const goAuthSrc = `package auth

import (
	"errors"
	"strings"
)

// Login authenticates a user and returns an error when the credentials are empty.
func Login(user, pass string) error {
	if user == "" {
		return errors.New("missing user")
	}
	return nil
}

// Logout ends a session.
func Logout(user string) error {
	_ = strings.TrimSpace(user)
	return nil
}

// Session is an authenticated session.
type Session struct {
	User string
}

// Refresh extends the session.
func (s *Session) Refresh() error {
	return nil
}
`

// TestIngestion_GoASTChunkingExtractsSymbols covers AC-013: a Go file with two
// exported functions and one method yields ≥3 function/method chunks, each
// carrying symbol_name, package_name, receiver_name (for the method) and a line
// range.
func TestIngestion_GoASTChunkingExtractsSymbols(t *testing.T) {
	t.Parallel()
	chunks, err := parse.Chunk("p", "auth/auth.go", "go", []byte(goAuthSrc))
	if err != nil {
		t.Fatalf("Chunk: %v", err)
	}

	funcs := findByType(chunks, chunk.TypeGoFunc)
	methods := findByType(chunks, chunk.TypeGoMethod)
	if len(funcs)+len(methods) < 3 {
		t.Fatalf("got %d func + %d method chunks, want ≥3", len(funcs), len(methods))
	}

	for _, name := range []string{"Login", "Logout", "Refresh"} {
		c := findBySymbol(chunks, name)
		if c == nil {
			t.Fatalf("no chunk for symbol %q", name)
		}
		if c.SymbolName() != name {
			t.Fatalf("symbol_name = %q, want %q", c.SymbolName(), name)
		}
		if got := c.Meta(astx.MetaPackageName); got != "auth" {
			t.Fatalf("%s package_name = %q, want auth", name, got)
		}
		if c.StartLine() == 0 || c.EndLine() < c.StartLine() {
			t.Fatalf("%s bad line range [%d,%d]", name, c.StartLine(), c.EndLine())
		}
		if c.Language() != "go" {
			t.Fatalf("%s language = %q, want go", name, c.Language())
		}
	}

	refresh := findBySymbol(chunks, "Refresh")
	if refresh.Type() != chunk.TypeGoMethod {
		t.Fatalf("Refresh type = %q, want go_method", refresh.Type())
	}
	if got := refresh.Meta(astx.MetaReceiverName); got != "Session" {
		t.Fatalf("Refresh receiver_name = %q, want Session", got)
	}
	if !strings.Contains(refresh.Meta(astx.MetaImports), "errors") {
		t.Fatalf("Refresh imports metadata = %q, want it to include the file imports", refresh.Meta(astx.MetaImports))
	}

	// A struct and an interface-free type are still chunked structurally.
	if s := findBySymbol(chunks, "Session"); s == nil || s.Type() != chunk.TypeGoStruct {
		t.Fatalf("expected a go_struct chunk for Session, got %+v", s)
	}
}

// TestIngestion_GoASTFallsBackToTextOnParseError covers AC-014: a Go file with a
// syntax error degrades to text chunking tagged text_fallback (the file is still
// indexed, no error returned).
func TestIngestion_GoASTFallsBackToTextOnParseError(t *testing.T) {
	t.Parallel()
	bad := "package broken\n\nfunc Oops( {\n\treturn\n" // unbalanced/garbled
	chunks, err := parse.Chunk("p", "broken.go", "go", []byte(bad))
	if err != nil {
		t.Fatalf("Chunk must not error on a Go syntax error (fallback expected): %v", err)
	}
	if len(chunks) == 0 {
		t.Fatal("expected text_fallback chunks for a malformed Go file")
	}
	for _, c := range chunks {
		if c.Type() != chunk.TypeTextFallback {
			t.Fatalf("chunk type = %q, want text_fallback", c.Type())
		}
	}
}

// TestIngestion_SQLChunkingExtractsDDLStatements covers AC-015: a migration with 3
// CREATE TABLE + 2 CREATE INDEX yields ≥5 statement chunks, each with table_name,
// operation_type, migration_order, file_path and a line range.
func TestIngestion_SQLChunkingExtractsDDLStatements(t *testing.T) {
	t.Parallel()
	sql := strings.Join([]string{
		"CREATE TABLE users (id serial PRIMARY KEY, name text NOT NULL);",
		"CREATE TABLE orders (id serial PRIMARY KEY, user_id int REFERENCES users(id));",
		"CREATE TABLE items (id serial PRIMARY KEY, sku text);",
		"CREATE INDEX idx_orders_user ON orders (user_id);",
		"CREATE UNIQUE INDEX idx_items_sku ON items (sku);",
	}, "\n")
	const fp = "migrations/0007_init.sql"
	chunks, err := parse.Chunk("p", fp, "sql", []byte(sql))
	if err != nil {
		t.Fatalf("Chunk: %v", err)
	}
	if len(chunks) < 5 {
		t.Fatalf("got %d chunks, want ≥5", len(chunks))
	}

	var tables, indexes int
	for _, c := range chunks {
		if c.FilePath() != fp {
			t.Fatalf("file_path = %q, want %q", c.FilePath(), fp)
		}
		if c.Meta(astx.MetaMigrationOrder) != "0007" {
			t.Fatalf("migration_order = %q, want 0007", c.Meta(astx.MetaMigrationOrder))
		}
		if c.Meta(astx.MetaTableName) == "" {
			t.Fatalf("chunk %q missing table_name", c.SymbolName())
		}
		if c.Meta(astx.MetaOperationType) == "" {
			t.Fatalf("chunk %q missing operation_type", c.SymbolName())
		}
		if c.StartLine() == 0 || c.EndLine() < c.StartLine() {
			t.Fatalf("bad line range [%d,%d] for %q", c.StartLine(), c.EndLine(), c.SymbolName())
		}
		switch c.Type() {
		case chunk.TypeSQLCreateTable:
			tables++
		case chunk.TypeSQLCreateIndex:
			indexes++
		}
	}
	if tables != 3 {
		t.Fatalf("got %d CREATE TABLE chunks, want 3", tables)
	}
	if indexes != 2 {
		t.Fatalf("got %d CREATE INDEX chunks, want 2", indexes)
	}

	// CREATE INDEX table_name resolves to the indexed table (the ON clause).
	idx := findBySymbol(chunks, "idx_orders_user")
	if idx == nil || idx.Meta(astx.MetaTableName) != "orders" {
		t.Fatalf("idx_orders_user table_name = %v, want orders", idx)
	}
}

// TestGoAST_StructAndInterface checks struct and interface declarations chunk with
// the right type and symbol.
func TestGoAST_StructAndInterface(t *testing.T) {
	t.Parallel()
	src := `package store

type Reader interface {
	Read(p []byte) (int, error)
}

type Buffer struct {
	data []byte
	off  int
}
`
	chunks, err := parse.Chunk("p", "store.go", "go", []byte(src))
	if err != nil {
		t.Fatalf("Chunk: %v", err)
	}
	if r := findBySymbol(chunks, "Reader"); r == nil || r.Type() != chunk.TypeGoInterface {
		t.Fatalf("Reader should be a go_interface chunk, got %+v", r)
	}
	if b := findBySymbol(chunks, "Buffer"); b == nil || b.Type() != chunk.TypeGoStruct {
		t.Fatalf("Buffer should be a go_struct chunk, got %+v", b)
	}
}

// TestGoAST_LargeFunctionSubSplit verifies an oversized function is sub-split into
// multiple chunks that all keep the function's symbol and type, each within the
// token budget (FR-004 + FR-005).
func TestGoAST_LargeFunctionSubSplit(t *testing.T) {
	t.Parallel()
	var b strings.Builder
	b.WriteString("package big\n\nfunc Huge() {\n")
	for i := 0; i < 300; i++ {
		fmt.Fprintf(&b, "\tx%d := compute(%d, %d, %d, %d)\n", i, i, i*2, i*3, i*4)
	}
	b.WriteString("}\n")

	const maxTokens = 40
	c := parse.New(parse.Options{MaxTokens: maxTokens})
	chunks, err := c.Chunk("p", "big.go", "go", []byte(b.String()))
	if err != nil {
		t.Fatalf("Chunk: %v", err)
	}
	parts := findByType(chunks, chunk.TypeGoFunc)
	if len(parts) < 2 {
		t.Fatalf("expected the huge function to be sub-split into ≥2 chunks, got %d", len(parts))
	}
	for _, p := range parts {
		if p.SymbolName() != "Huge" {
			t.Fatalf("sub-split chunk symbol = %q, want Huge", p.SymbolName())
		}
		if got := len(strings.Fields(p.Content())); got > maxTokens {
			t.Fatalf("sub-split chunk has %d tokens, exceeds %d", got, maxTokens)
		}
		if p.Meta(astx.MetaPart) == "" {
			t.Fatalf("sub-split chunk missing part metadata")
		}
	}
}

// TestGoAST_ContentHashStableOnSymbolChange covers ADR-0005: renaming a function
// (changing its symbol) changes its content_hash; editing one function's body
// leaves the OTHER function's hash unchanged, so reindex only re-embeds the
// affected chunk.
func TestGoAST_ContentHashStableOnSymbolChange(t *testing.T) {
	t.Parallel()
	v1 := `package m

func Alpha() int { return 1 }

func Beta() int { return 2 }
`
	// v2: rename Alpha→AlphaRenamed and change its body; Beta is untouched.
	v2 := `package m

func AlphaRenamed() int { return 10 }

func Beta() int { return 2 }
`
	c1, err := parse.Chunk("p", "m.go", "go", []byte(v1))
	if err != nil {
		t.Fatalf("Chunk v1: %v", err)
	}
	c2, err := parse.Chunk("p", "m.go", "go", []byte(v2))
	if err != nil {
		t.Fatalf("Chunk v2: %v", err)
	}

	beta1, beta2 := findBySymbol(c1, "Beta"), findBySymbol(c2, "Beta")
	if beta1 == nil || beta2 == nil {
		t.Fatal("missing Beta chunk in one version")
	}
	if beta1.ContentHash() != beta2.ContentHash() {
		t.Fatal("unchanged Beta must keep a stable content_hash across the edit")
	}

	alpha := findBySymbol(c1, "Alpha")
	renamed := findBySymbol(c2, "AlphaRenamed")
	if alpha == nil || renamed == nil {
		t.Fatal("missing Alpha/AlphaRenamed chunk")
	}
	if alpha.ContentHash() == renamed.ContentHash() {
		t.Fatal("renaming the symbol must change the content_hash (ADR-0005)")
	}
}

const javaSpringSrc = `package com.example.app;

import java.util.List;
import org.springframework.web.bind.annotation.RestController;
import org.springframework.stereotype.Service;
import org.springframework.scheduling.annotation.Scheduled;

@RestController
public class UserController {

    private final UserService service;

    public UserController(UserService service) {
        this.service = service;
    }

    @GetMapping("/users")
    public List<String> list() {
        return service.names();
    }
}

@Service
public class UserService {
    public List<String> names() {
        return List.of("a", "b");
    }

    @Scheduled(fixedRate = 1000)
    public void cleanup() {
        // periodic cleanup
    }
}
`

// TestIngestion_JavaASTChunkingExtractsSymbols exercises the Java structural
// parser: classes, methods, constructors and Spring stereotypes.
func TestIngestion_JavaASTChunkingExtractsSymbols(t *testing.T) {
	t.Parallel()
	chunks, err := parse.Chunk("p", "UserController.java", "java", []byte(javaSpringSrc))
	if err != nil {
		t.Fatalf("Chunk: %v", err)
	}

	controller := findBySymbol(chunks, "UserController")
	if controller == nil || controller.Type() != chunk.TypeJavaClass {
		t.Fatalf("UserController should be a java_class chunk, got %+v", controller)
	}
	if got := controller.Meta(astx.MetaStereotype); got != "controller" {
		t.Fatalf("UserController stereotype = %q, want controller", got)
	}

	service := findBySymbol(chunks, "UserService")
	if service == nil || service.Meta(astx.MetaStereotype) != "service" {
		t.Fatalf("UserService stereotype = %v, want service", service)
	}

	// Methods carry class_name + method_name.
	list := findBySymbol(chunks, "list")
	if list == nil || list.Type() != chunk.TypeJavaMethod {
		t.Fatalf("list should be a java_method chunk, got %+v", list)
	}
	if list.Meta(astx.MetaClassName) != "UserController" || list.Meta(astx.MetaMethodName) != "list" {
		t.Fatalf("list metadata = %v", list.Metadata())
	}

	// The constructor is classified distinctly from a method.
	ctor := findByType(chunks, chunk.TypeJavaConstructor)
	if len(ctor) != 1 || ctor[0].SymbolName() != "UserController" {
		t.Fatalf("expected one constructor chunk for UserController, got %+v", ctor)
	}

	// @Scheduled is detected as a method-level stereotype.
	cleanup := findBySymbol(chunks, "cleanup")
	if cleanup == nil || cleanup.Meta(astx.MetaStereotype) != "scheduled-job" {
		t.Fatalf("cleanup stereotype = %v, want scheduled-job", cleanup)
	}
}

// TestIngestion_JavaStereotypes is a table-driven check of the stereotype mapping
// across all supported annotations.
func TestIngestion_JavaStereotypes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		annotation string
		want       string
	}{
		{"@Controller", "controller"},
		{"@RestController", "controller"},
		{"@Service", "service"},
		{"@Repository", "repository"},
		{"@Component", "component"},
		{"@Configuration", "configuration"},
	}
	for _, tt := range tests {
		t.Run(tt.annotation, func(t *testing.T) {
			t.Parallel()
			src := fmt.Sprintf("package x;\n\n%s\npublic class Widget {\n}\n", tt.annotation)
			chunks, err := parse.Chunk("p", "Widget.java", "java", []byte(src))
			if err != nil {
				t.Fatalf("Chunk: %v", err)
			}
			w := findBySymbol(chunks, "Widget")
			if w == nil {
				t.Fatal("no Widget chunk")
			}
			if got := w.Meta(astx.MetaStereotype); got != tt.want {
				t.Fatalf("stereotype = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestIngestion_JavaFallsBackOnUnbalancedBraces verifies the structural parser
// degrades to text_fallback when braces are unbalanced.
func TestIngestion_JavaFallsBackOnUnbalancedBraces(t *testing.T) {
	t.Parallel()
	src := "package x;\npublic class Broken {\n  void m() {\n" // missing closes
	chunks, err := parse.Chunk("p", "Broken.java", "java", []byte(src))
	if err != nil {
		t.Fatalf("Chunk must not error (fallback expected): %v", err)
	}
	if len(chunks) == 0 {
		t.Fatal("expected fallback chunks")
	}
	for _, c := range chunks {
		if c.Type() != chunk.TypeTextFallback {
			t.Fatalf("chunk type = %q, want text_fallback", c.Type())
		}
	}
}

// TestJavaAST_TextBlockWithBracesAndQuotes verifies that Java 15+ text blocks
// ("""...""") are correctly masked so embedded braces and double-quotes do not
// leak into brace matching. A valid class whose method contains a text block
// with '{', '}' and '"' must parse as structural chunks (not text_fallback)
// and must yield the expected class+method boundaries.
func TestJavaAST_TextBlockWithBracesAndQuotes(t *testing.T) {
	t.Parallel()
	src := `package com.example;

public class TextBlockDemo {
    public String template() {
        String html = """
            <html>
                <body>{"key": "value"}</body>
            </html>
            """;
        return html;
    }
}
`
	chunks, err := parse.Chunk("p", "TextBlockDemo.java", "java", []byte(src))
	if err != nil {
		t.Fatalf("Chunk: %v", err)
	}
	// Must not fall back to text_fallback — structural parsing must succeed.
	for _, c := range chunks {
		if c.Type() == chunk.TypeTextFallback {
			t.Fatalf("got text_fallback; text block with braces/quotes inside method caused mis-split or ErrUnbalanced")
		}
	}
	// Class must be found as a structural java_class chunk.
	cls := findBySymbol(chunks, "TextBlockDemo")
	if cls == nil || cls.Type() != chunk.TypeJavaClass {
		t.Fatalf("expected java_class chunk for TextBlockDemo, got %+v", cls)
	}
	// Method must be found as a structural java_method chunk.
	method := findBySymbol(chunks, "template")
	if method == nil || method.Type() != chunk.TypeJavaMethod {
		t.Fatalf("expected java_method chunk for template, got %+v", method)
	}
	if method.Meta(astx.MetaClassName) != "TextBlockDemo" {
		t.Fatalf("template class_name = %q, want TextBlockDemo", method.Meta(astx.MetaClassName))
	}
}

// TestSQL_EStringBackslashEscape verifies that a Postgres E-string containing a
// backslash-escaped single quote (E'it\'s') is not split mid-string. Without
// the fix, skipQuoted would treat \' as a closing quote, producing two chunks
// instead of one.
func TestSQL_EStringBackslashEscape(t *testing.T) {
	t.Parallel()
	sql := `SELECT E'it\'s a test' AS note FROM dual;`
	chunks, err := parse.Chunk("p", "0001_test.sql", "sql", []byte(sql))
	if err != nil {
		t.Fatalf("Chunk: %v", err)
	}
	if len(chunks) != 1 {
		t.Fatalf("got %d chunks, want 1 — statement must not be split at the backslash-escaped quote", len(chunks))
	}
}

// TestSQL_ViewFunctionTriggerAndAlter exercises the remaining DDL classifications
// and dollar-quoted function bodies (the ';' inside the body must not split it).
func TestSQL_ViewFunctionTriggerAndAlter(t *testing.T) {
	t.Parallel()
	sql := strings.Join([]string{
		"ALTER TABLE users ADD COLUMN email text;",
		"CREATE VIEW active_users AS SELECT * FROM users WHERE active;",
		"CREATE FUNCTION bump() RETURNS trigger AS $$",
		"BEGIN",
		"  NEW.updated_at := now();",
		"  RETURN NEW;",
		"END;",
		"$$ LANGUAGE plpgsql;",
		"CREATE TRIGGER trg_bump BEFORE UPDATE ON users FOR EACH ROW EXECUTE FUNCTION bump();",
	}, "\n")
	chunks, err := parse.Chunk("p", "0010_more.sql", "sql", []byte(sql))
	if err != nil {
		t.Fatalf("Chunk: %v", err)
	}
	want := map[chunk.Type]string{
		chunk.TypeSQLAlterTable:     "users",
		chunk.TypeSQLCreateView:     "active_users",
		chunk.TypeSQLCreateFunction: "bump",
		chunk.TypeSQLCreateTrigger:  "trg_bump",
	}
	for typ, sym := range want {
		cs := findByType(chunks, typ)
		if len(cs) != 1 {
			t.Fatalf("type %s: got %d chunks, want 1 (chunks=%d)", typ, len(cs), len(chunks))
		}
		if cs[0].SymbolName() != sym {
			t.Fatalf("type %s symbol = %q, want %q", typ, cs[0].SymbolName(), sym)
		}
	}
	// The dollar-quoted body kept the function as a single chunk: its content must
	// include the END; inside the body.
	fn := findByType(chunks, chunk.TypeSQLCreateFunction)[0]
	if !strings.Contains(fn.Content(), "RETURN NEW;") {
		t.Fatalf("function chunk lost its dollar-quoted body: %q", fn.Content())
	}
}
