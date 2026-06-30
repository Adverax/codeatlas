package modes

import (
	"strings"
	"testing"

	"github.com/adverax/codeatlas/internal/retrieval/search"
)

func TestParseAndValid(t *testing.T) {
	tests := []struct {
		in    string
		mode  Mode
		valid bool
	}{
		{"", ModeStandard, true},
		{"standard", ModeStandard, true},
		{"risk", ModeRisk, true},
		{"RISK", ModeRisk, true},
		{" onboarding ", ModeOnboarding, true},
		{"bogus", ModeStandard, false},
	}
	for _, tt := range tests {
		if got := Parse(tt.in); got != tt.mode {
			t.Errorf("Parse(%q)=%q, want %q", tt.in, got, tt.mode)
		}
		if got := Valid(tt.in); got != tt.valid {
			t.Errorf("Valid(%q)=%v, want %v", tt.in, got, tt.valid)
		}
	}
}

func TestClassify(t *testing.T) {
	tests := []struct {
		q    string
		want Mode
	}{
		{"What are the architectural risks in payments?", ModeRisk},
		{"What could go wrong with the queue?", ModeRisk},
		{"Generate an onboarding plan for a new backend dev", ModeOnboarding},
		{"How do I get started as a new developer?", ModeOnboarding},
		{"Where is JWT validation implemented?", ModeStandard},
		{"Explain the onboarding risks", ModeRisk}, // risk precedence
		// Word-boundary false-positive guards: these must NOT classify as risk/onboarding.
		{"asterisk", ModeStandard},         // "risk" inside "asterisk" must not fire
		{"brisk walk", ModeStandard},       // "risk" inside "brisk" must not fire
		{"new development plan", ModeStandard}, // "new dev" prefix of "development" must not fire
		// Whole-word positives that must still work after the fix.
		{"what are the risks in X", ModeRisk},    // "risks" as a whole word
		{"onboard me to the codebase", ModeOnboarding}, // "onboard" as a whole word
	}
	for _, tt := range tests {
		if got := Classify(tt.q); got != tt.want {
			t.Errorf("Classify(%q)=%q, want %q", tt.q, got, tt.want)
		}
	}
}

func TestShapeQueryAddsKeywords(t *testing.T) {
	q := "risks in payments"
	if got := ShapeQuery(ModeStandard, q); got != q {
		t.Errorf("standard ShapeQuery changed the query: %q", got)
	}
	if got := ShapeQuery(ModeRisk, q); !strings.Contains(got, "tests") || !strings.Contains(got, "ADR") {
		t.Errorf("risk ShapeQuery missing risk keywords: %q", got)
	}
	if got := ShapeQuery(ModeOnboarding, q); !strings.Contains(got, "README") || !strings.Contains(got, "Makefile") {
		t.Errorf("onboarding ShapeQuery missing onboarding keywords: %q", got)
	}
}

func TestTopKWidensForModes(t *testing.T) {
	if got := TopK(ModeStandard, 10); got != 10 {
		t.Errorf("standard TopK=%d, want 10", got)
	}
	if got := TopK(ModeRisk, 10); got <= 10 {
		t.Errorf("risk TopK=%d, want >10", got)
	}
}

func TestSystemPrompt(t *testing.T) {
	if SystemPrompt(ModeStandard) != "" {
		t.Error("standard SystemPrompt should be empty (generator keeps its default)")
	}
	if !strings.Contains(SystemPrompt(ModeRisk), "risk analyst") {
		t.Error("risk SystemPrompt missing analyst framing")
	}
	if !strings.Contains(SystemPrompt(ModeOnboarding), "onboarding guide") {
		t.Error("onboarding SystemPrompt missing onboarding framing")
	}
}

func TestHasTestFile(t *testing.T) {
	with := []search.ChunkHit{{FilePath: "internal/payments/service_test.go"}}
	without := []search.ChunkHit{{FilePath: "internal/payments/service.go"}}
	if !HasTestFile(with) {
		t.Error("HasTestFile missed a _test.go file")
	}
	if HasTestFile(without) {
		t.Error("HasTestFile false-positived on a non-test file")
	}
}

func TestHasSetupDoc(t *testing.T) {
	cases := []struct {
		path string
		want bool
	}{
		{"README.md", true},
		{"docker-compose.yml", true},
		{"Makefile", true},
		{"docs/setup.md", true},
		{"internal/app/server.go", false},
	}
	for _, c := range cases {
		got := HasSetupDoc([]search.ChunkHit{{FilePath: c.path}})
		if got != c.want {
			t.Errorf("HasSetupDoc(%q)=%v, want %v", c.path, got, c.want)
		}
	}
}

func TestModuleDir(t *testing.T) {
	chunks := []search.ChunkHit{
		{FilePath: "internal/payments/service.go"},
		{FilePath: "internal/payments/handler.go"},
	}
	if got := ModuleDir(chunks); got != "internal/payments" {
		t.Errorf("ModuleDir=%q, want internal/payments", got)
	}
	if got := ModuleDir(nil); got != "" {
		t.Errorf("ModuleDir(nil)=%q, want empty", got)
	}
	single := []search.ChunkHit{{FilePath: "internal/app/server.go"}}
	if got := ModuleDir(single); got != "internal/app" {
		t.Errorf("ModuleDir(single)=%q, want internal/app", got)
	}
}
