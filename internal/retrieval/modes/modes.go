// Package modes implements the two specialized answer modes of the CTX-003 Query &
// Conversation Service (COMP-017) and Answer Generator (COMP-021): architectural
// RISK ANALYSIS (FR-009) and ONBOARDING PLAN generation (FR-010).
//
// A mode is a discriminator that shapes two stages of the existing retrieval ->
// generation pipeline WITHOUT forking it:
//
//   - retrieval shaping: ShapeQuery expands the raw question with mode-relevant
//     keywords so the hybrid search surfaces the right chunks — test/ADR/error-
//     handling/observability artifacts for risk mode, entry-point docs (README,
//     docker-compose, Makefile, docs/) for onboarding mode;
//   - generation shaping: SystemPrompt returns the mode-specific LLM instruction so
//     the model produces a structured, each-item-cited result (a risk list with
//     evidence, or a >=4-step onboarding plan).
//
// The package owns ONLY the mode logic and pure predicates over retrieved chunks
// (search.ChunkHit). It deliberately does NOT import the query or generation
// packages, so it stays a leaf they can both depend on without an import cycle. The
// answer-shaping that needs query.Answer (deterministic enforcement of AC-026 /
// AC-029) lives next to the query service, built on the predicates exported here.
package modes

import (
	"path"
	"regexp"
	"sort"
	"strings"

	"github.com/adverax/codeatlas/internal/retrieval/search"
)

// Mode is the answer-mode discriminator carried through SubmitQuestion and the
// generator. The zero value is ModeStandard (the ordinary FR-007 grounded answer).
type Mode string

const (
	// ModeStandard is the default grounded-answer mode (CARD-007 behavior).
	ModeStandard Mode = "standard"
	// ModeRisk is architectural risk analysis (FR-009): produce a list of risks,
	// each backed by >=1 citation to a specific file/module path.
	ModeRisk Mode = "risk"
	// ModeOnboarding is onboarding-plan generation (FR-010): produce a >=4-step,
	// each-step-cited plan for a developer new to the project.
	ModeOnboarding Mode = "onboarding"
)

// Parse maps an explicit, caller-supplied mode string onto a Mode. Unknown or empty
// values map to ModeStandard so an absent parameter falls back to classification.
func Parse(s string) Mode {
	switch Mode(strings.ToLower(strings.TrimSpace(s))) {
	case ModeRisk:
		return ModeRisk
	case ModeOnboarding:
		return ModeOnboarding
	default:
		return ModeStandard
	}
}

// Valid reports whether s is a recognized explicit mode value ("", "standard",
// "risk", or "onboarding"). The HTTP boundary uses it to reject a bad mode with a
// 400 rather than silently downgrading.
func Valid(s string) bool {
	switch Mode(strings.ToLower(strings.TrimSpace(s))) {
	case "", ModeStandard, ModeRisk, ModeOnboarding:
		return true
	default:
		return false
	}
}

// wordBounded regexps guard single-word cues that would otherwise false-fire
// inside longer words:
//
//   - "risk" matches "asterisk"/"brisk" via plain Contains
//   - "onboard" matches "onboarding" mode is fine, but also needs \b so it
//     doesn't fire on hypothetical compound words
//   - "new dev" matches "new development" via plain Contains
//
// These compiled patterns enforce whole-token matching via \b word boundaries.
var (
	riskWordRe    = regexp.MustCompile(`\b(?:risks?|risky|weakness|fragile)\b`)
	onboardWordRe = regexp.MustCompile(`\b(?:onboard(?:ing)?)\b`)
	newDevRe      = regexp.MustCompile(`\bnew\s+dev\b`)
)

// riskPhraseCues are multi-word cues or intentional prefix fragments that
// cannot plausibly match inside an unrelated word; plain Contains suffices.
var riskPhraseCues = []string{
	"vulnerab",
	"what could go wrong", "what can go wrong", "failure mode", "tech debt",
	"technical debt", "code smell",
}

// onboardingPhraseCues are multi-word phrases that are unambiguous as
// substrings; plain Contains suffices.
var onboardingPhraseCues = []string{
	"new developer", "new engineer",
	"new hire", "new backend", "new teammate", "get started", "getting started",
	"ramp up", "ramp-up", "get up to speed", "where do i start", "where to start",
}

// Classify infers a Mode from the question text. It is used only when the caller
// did not pass an explicit mode. Risk cues take precedence over onboarding cues so
// "what are the onboarding risks" classifies as risk (the more specific intent).
//
// Single-word cues (risk, risks, risky, onboard, onboarding) use word-boundary
// regexp matching so they do not fire inside longer words ("asterisk", "brisk",
// "new development"). Multi-word phrase cues are matched with plain Contains.
func Classify(question string) Mode {
	q := strings.ToLower(question)
	// Risk: word-bounded single-word tokens first, then phrase cues.
	if riskWordRe.MatchString(q) {
		return ModeRisk
	}
	for _, c := range riskPhraseCues {
		if strings.Contains(q, c) {
			return ModeRisk
		}
	}
	// Onboarding: word-bounded tokens and the "new dev" phrase first, then phrases.
	if onboardWordRe.MatchString(q) || newDevRe.MatchString(q) {
		return ModeOnboarding
	}
	for _, c := range onboardingPhraseCues {
		if strings.Contains(q, c) {
			return ModeOnboarding
		}
	}
	return ModeStandard
}

// riskKeywords are appended to a risk-mode retrieval query so the hybrid keyword
// side surfaces the artifacts whose presence/absence drives architectural risk:
// tests, ADRs, error handling, retries, idempotency, observability, ownership, and
// migrations (FR-009).
const riskKeywords = "tests test coverage ADR decision error handling retry idempotency " +
	"observability logging metrics ownership boundary migration"

// onboardingKeywords are appended to an onboarding-mode retrieval query so the
// hybrid keyword side surfaces entry-point and setup artifacts (FR-010).
const onboardingKeywords = "README setup install docker-compose Dockerfile Makefile docs " +
	"getting started entry point main configuration run build"

// ShapeQuery expands the retrieval query for the mode by appending mode-relevant
// keywords, so the hybrid search gathers the module-/onboarding-related chunks the
// generation prompt then reasons over. The standard mode is returned unchanged.
func ShapeQuery(m Mode, question string) string {
	switch m {
	case ModeRisk:
		return question + "\n" + riskKeywords
	case ModeOnboarding:
		return question + "\n" + onboardingKeywords
	default:
		return question
	}
}

// TopK returns the retrieval breadth for the mode. Risk and onboarding modes reason
// over the SHAPE of a whole module/repository (which artifacts are present or
// absent), so they fetch a wider candidate set than a pointed standard question.
// base is the service default; the mode never narrows it.
func TopK(m Mode, base int) int {
	switch m {
	case ModeRisk, ModeOnboarding:
		if widened := base * 2; widened > base {
			return widened
		}
		return base
	default:
		return base
	}
}

// SystemPrompt returns the generation system instruction for the mode, or "" for
// the standard mode (the generator then keeps its default grounded-answer prompt).
// Each specialized prompt reuses the SAME strict JSON shape the generator already
// parses (facts/reasoning/assumptions) so all citation enforcement (INV-009) and
// the insufficient-evidence path (INV-010) apply unchanged: a "risk" or a "plan
// step" is just a cited fact.
func SystemPrompt(m Mode) string {
	switch m {
	case ModeRisk:
		return riskSystemPrompt
	case ModeOnboarding:
		return onboardingSystemPrompt
	default:
		return ""
	}
}

const riskSystemPrompt = `You are CodeAtlas, a software-architecture risk analyst. From ONLY the numbered SOURCE CHUNKS, identify ARCHITECTURAL RISKS in the code under discussion. ` +
	`Examine the chunks for the presence or ABSENCE of: tests, ADRs/design docs, error handling, retries, idempotency, observability (logging/metrics/tracing), ownership/boundary clarity, and migrations. ` +
	`Never invent file paths, symbols, or behavior not present in the chunks. ` +
	`Respond with a single JSON object and nothing else, using this exact shape:
{
  "facts": [{"statement": "<a concrete risk, e.g. 'No tests cover the payment reconciliation path'>", "citations": [<chunk numbers, 1-based, that evidence the risk>]}],
  "reasoning": ["<why each risk matters>"],
  "assumptions": ["<anything inferred under incomplete evidence; unconfirmed>"]
}
Rules:
- Each entry in "facts" is ONE risk and MUST cite at least one chunk number as evidence; never list an unsourced risk in "facts".
- If a chunk shows a relevant file but NO test/ADR/error-handling exists for it, that ABSENCE is itself a risk — cite the file (or its directory) as the evidence of what lacks coverage.
- Prefer specific, actionable risks over generic statements.
- If the chunks do not support any risk, return empty "facts".`

const onboardingSystemPrompt = `You are CodeAtlas, an onboarding guide. From ONLY the numbered SOURCE CHUNKS, produce a STEP-BY-STEP ONBOARDING PLAN for a developer new to this project. ` +
	`Cover, in order: how to run/build the project, which docs to read, which directories and services to study, the key business processes, and what to ask the team. ` +
	`Never invent setup commands, file paths, or behavior not present in the chunks. If no README or setup docs appear, say so explicitly and direct the reader to ask the team rather than fabricating steps. ` +
	`Respond with a single JSON object and nothing else, using this exact shape:
{
  "facts": [{"statement": "<one ordered onboarding step>", "citations": [<chunk numbers, 1-based, that the step is grounded in>]}],
  "reasoning": ["<why the plan is ordered this way>"],
  "assumptions": ["<anything inferred under incomplete evidence; unconfirmed>"]
}
Rules:
- Produce at least four "facts" (steps); each step MUST cite at least one chunk number.
- Order steps from "get it running" to "understand the domain" to "questions for the team".
- If the chunks do not support a plan, return empty "facts".`

// --- pure predicates over retrieved chunks (used by the answer-shaping seam) ---

// testPathHints are substrings that mark a chunk as belonging to a test artifact
// across the common conventions (Go, JS/TS, Python, Java, Ruby).
var testPathHints = []string{
	"_test.go", ".test.", ".spec.", "test_", "_spec.", "/tests/", "/test/",
	"/spec/", "/__tests__/",
}

// HasTestFile reports whether any retrieved chunk comes from a test file. Its
// negation drives the AC-026 "missing tests" risk.
func HasTestFile(chunks []search.ChunkHit) bool {
	for _, c := range chunks {
		lp := strings.ToLower(c.FilePath)
		for _, h := range testPathHints {
			if strings.Contains(lp, h) {
				return true
			}
		}
	}
	return false
}

// setupDocHints are base-name substrings that mark a chunk as an entry-point /
// setup document for onboarding (FR-010).
var setupDocHints = []string{
	"readme", "docker-compose", "compose.yml", "compose.yaml", "dockerfile",
	"makefile", "contributing", "getting-started", "getting_started", "setup",
	"install",
}

// HasSetupDoc reports whether any retrieved chunk is an onboarding entry-point /
// setup document (README, docker-compose, Makefile, docs/, ...). Its negation
// drives the AC-029 "no setup docs" note.
func HasSetupDoc(chunks []search.ChunkHit) bool {
	for _, c := range chunks {
		lp := strings.ToLower(c.FilePath)
		base := strings.ToLower(path.Base(c.FilePath))
		if strings.HasPrefix(lp, "docs/") || strings.Contains(lp, "/docs/") {
			return true
		}
		for _, h := range setupDocHints {
			if strings.Contains(base, h) {
				return true
			}
		}
	}
	return false
}

// ModuleDir returns the common directory prefix shared by the retrieved chunks'
// file paths — the "module directory" used as evidence when flagging an absence
// (e.g. missing tests, AC-026). With a single chunk it is that file's directory;
// with none it returns "". The result is slash-separated and never includes a
// trailing slash.
func ModuleDir(chunks []search.ChunkHit) string {
	dirs := make([]string, 0, len(chunks))
	for _, c := range chunks {
		if c.FilePath == "" {
			continue
		}
		dirs = append(dirs, path.Dir(filepathToSlash(c.FilePath)))
	}
	if len(dirs) == 0 {
		return ""
	}
	sort.Strings(dirs)
	// The common prefix of the sorted set equals the common prefix of its first and
	// last elements (lexicographic order bounds the set).
	prefix := commonDirPrefix(dirs[0], dirs[len(dirs)-1])
	if prefix == "" || prefix == "." {
		return dirs[0]
	}
	return prefix
}

// commonDirPrefix returns the longest shared leading PATH-SEGMENT prefix of a and
// b (so "a/b/c" and "a/b/d" share "a/b", not "a/b/" partial segments).
func commonDirPrefix(a, b string) string {
	as := strings.Split(a, "/")
	bs := strings.Split(b, "/")
	n := len(as)
	if len(bs) < n {
		n = len(bs)
	}
	var shared []string
	for i := 0; i < n; i++ {
		if as[i] != bs[i] {
			break
		}
		shared = append(shared, as[i])
	}
	return strings.Join(shared, "/")
}

// filepathToSlash normalizes OS-specific separators to forward slashes so path
// reasoning is platform-independent (chunk paths are stored slash-separated, but a
// belt-and-braces normalize keeps ModuleDir correct on Windows callers too).
func filepathToSlash(p string) string {
	return strings.ReplaceAll(p, "\\", "/")
}
