package generation

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/adverax/codeatlas/internal/retrieval/assembly"
	"github.com/adverax/codeatlas/internal/retrieval/modes"
	"github.com/adverax/codeatlas/internal/retrieval/query"
)

// systemPrompt instructs the LLM to ground every fact in the supplied chunks and
// to return a strict Facts / Reasoning / Assumptions structure (FR-007). The
// "[n]" citation markers reference the 1-based chunk numbers in the user message.
const systemPrompt = `You are CodeAtlas, a code-architecture assistant. Answer ONLY from the numbered SOURCE CHUNKS provided. ` +
	`Never invent file paths, symbol names, or behavior that is not present in the chunks. ` +
	`Respond with a single JSON object and nothing else, using this exact shape:
{
  "facts": [{"statement": "<claim directly supported by the chunks>", "citations": [<chunk numbers, 1-based>]}],
  "reasoning": ["<inference drawn from the facts>"],
  "assumptions": ["<statement made under insufficient data, treat as unconfirmed>"]
}
Rules:
- Every entry in "facts" MUST cite at least one chunk number; do not place an unsourced claim in "facts".
- Put inferences (not directly stated by a chunk) in "reasoning".
- Put anything you are unsure of in "assumptions"; these are unconfirmed.
- If the chunks do not support an answer, return empty "facts".`

// buildMessages assembles the chat messages for one generation: the system
// instruction, prior conversation turns (for follow-up coherence), and the user
// message carrying the question plus the numbered source chunks. The returned
// string is the user content prior to masking; the caller masks it when the policy
// requires it.
func buildMessages(in query.GenerateInput) (system string, conversation []Message, user string) {
	// CARD-013: a specialized mode (risk / onboarding) overrides only the system
	// instruction; the user message (question + numbered chunks) and all downstream
	// parsing / citation enforcement (INV-009) stay identical, so a risk or a plan
	// step is just a cited fact. The standard mode keeps the default prompt.
	system = systemPrompt
	if p := modes.SystemPrompt(in.Mode); p != "" {
		system = p
	}

	conversation = make([]Message, 0, len(in.Conversation)*2)
	for _, t := range in.Conversation {
		if strings.TrimSpace(t.Question) != "" {
			conversation = append(conversation, Message{Role: RoleUser, Content: t.Question})
		}
		if strings.TrimSpace(t.Answer) != "" {
			conversation = append(conversation, Message{Role: RoleAssistant, Content: t.Answer})
		}
	}

	var b strings.Builder
	b.WriteString("QUESTION:\n")
	b.WriteString(in.Question)
	b.WriteString("\n\nSOURCE CHUNKS:\n")
	for i, c := range in.Context.Chunks {
		fmt.Fprintf(&b, "[%d] %s", i+1, c.FilePath)
		if c.SymbolName != "" {
			fmt.Fprintf(&b, " (%s)", c.SymbolName)
		}
		fmt.Fprintf(&b, " lines %d-%d:\n%s\n\n", c.StartLine, c.EndLine, c.Content)
	}
	return system, conversation, b.String()
}

// llmAnswer is the structured JSON the LLM is asked to return.
type llmAnswer struct {
	Facts []struct {
		Statement string `json:"statement"`
		Citations []int  `json:"citations"`
	} `json:"facts"`
	Reasoning   []string `json:"reasoning"`
	Assumptions []string `json:"assumptions"`
}

// parseLLMAnswer extracts the JSON object from the model output. Models sometimes
// wrap JSON in prose or a ```json fence; we extract the first balanced object.
func parseLLMAnswer(content string) (llmAnswer, error) {
	raw := extractJSONObject(content)
	if raw == "" {
		return llmAnswer{}, fmt.Errorf("generation: no JSON object in model output")
	}
	var a llmAnswer
	if err := json.Unmarshal([]byte(raw), &a); err != nil {
		return llmAnswer{}, fmt.Errorf("generation: parse model output: %w", err)
	}
	return a, nil
}

// extractJSONObject returns the first balanced {...} span in s, ignoring braces
// inside JSON string literals. Returns "" when none is found.
func extractJSONObject(s string) string {
	start := strings.IndexByte(s, '{')
	if start < 0 {
		return ""
	}
	depth := 0
	inStr := false
	escaped := false
	for i := start; i < len(s); i++ {
		c := s[i]
		switch {
		case escaped:
			escaped = false
		case c == '\\' && inStr:
			escaped = true
		case c == '"':
			inStr = !inStr
		case inStr:
			// skip
		case c == '{':
			depth++
		case c == '}':
			depth--
			if depth == 0 {
				return s[start : i+1]
			}
		}
	}
	return ""
}

// toCitation maps an assembled context chunk to a COMP-023 citation record.
func toCitation(c assembly.ContextChunk) query.Citation {
	return query.Citation{
		ChunkID:    c.ChunkID,
		FilePath:   c.FilePath,
		StartLine:  c.StartLine,
		EndLine:    c.EndLine,
		SymbolName: c.SymbolName,
		Language:   c.Language,
		SnapshotID: c.SnapshotID,
		CommitHash: c.CommitHash,
	}
}

// renderText renders the structured answer into a single human-readable string
// with distinct Facts / Reasoning / Assumptions sections (FR-007, AC-020). Facts
// carry inline citation markers; assumptions are labelled "unconfirmed" (AC-022).
func renderText(facts []query.Fact, reasoning, assumptions []string, chunkIndex map[string]int) string {
	var b strings.Builder
	b.WriteString("Facts:\n")
	if len(facts) == 0 {
		b.WriteString("- (none directly evidenced by the indexed sources)\n")
	}
	for _, f := range facts {
		b.WriteString("- ")
		b.WriteString(f.Statement)
		for _, c := range f.Citations {
			if n, ok := chunkIndex[c.ChunkID]; ok {
				fmt.Fprintf(&b, " [%d]", n)
			}
		}
		b.WriteString("\n")
	}

	b.WriteString("\nReasoning:\n")
	if len(reasoning) == 0 {
		b.WriteString("- (none)\n")
	}
	for _, r := range reasoning {
		fmt.Fprintf(&b, "- %s\n", r)
	}

	b.WriteString("\nAssumptions:\n")
	if len(assumptions) == 0 {
		b.WriteString("- (none)\n")
	}
	for _, a := range assumptions {
		fmt.Fprintf(&b, "- %s (unconfirmed)\n", a)
	}
	return b.String()
}
