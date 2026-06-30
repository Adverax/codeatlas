package query

import (
	"regexp"
	"strings"
)

// deicticRe matches standalone deictic / anaphoric references whose referent
// lives in the prior conversation rather than the question itself ("there", "it",
// "that", "this", "those", "them", "they"). A follow-up containing one of these
// without naming its own subject relies on conversation context (FR-023).
var deicticRe = regexp.MustCompile(`(?i)\b(there|it|its|that|this|those|these|them|they|their)\b`)

// resolvedQuery is the outcome of grounding a question against a conversation.
type resolvedQuery struct {
	// Text is the query text to embed and search with. For a follow-up it is the
	// prior topic prepended to the question so the embedding carries the resolved
	// scope; otherwise it is the question verbatim.
	Text string
	// Topic is the subject this turn is about (carried into the new turn so the
	// next follow-up can resolve against it).
	Topic string
	// NeedsClarification is true when the question references prior context (a
	// deictic reference) but there is no prior turn to resolve it against (AC-070):
	// the system must not assume any module scope.
	NeedsClarification bool
}

// resolveFollowUp grounds question against conv (FR-023):
//
//   - When question references prior context (a deictic reference) AND the
//     conversation has prior turns, it prepends the prior turn's topic so the
//     retrieval embedding is scoped to that subject (AC-069).
//   - When question references prior context but there is NO prior turn, it flags
//     NeedsClarification and does not assume any scope (AC-070).
//   - Otherwise the question stands alone and becomes its own topic.
func resolveFollowUp(question string, conv *Conversation) resolvedQuery {
	q := strings.TrimSpace(question)
	refsPrior := deicticRe.MatchString(q)

	if !refsPrior {
		// Self-contained question: it is its own topic.
		return resolvedQuery{Text: q, Topic: q}
	}

	last, ok := conv.LastTurn()
	if !ok {
		// AC-070: deictic reference with no prior turn — do not assume any module.
		return resolvedQuery{Text: q, NeedsClarification: true}
	}

	topic := last.Topic
	if topic == "" {
		topic = last.Question
	}
	// AC-069: scope the retrieval embedding to the prior topic by prepending it,
	// so e.g. "What are the risks there?" after "the payments module" embeds with
	// the payments-module subject and retrieves payments-related chunks.
	return resolvedQuery{
		Text:  topic + " " + q,
		Topic: topic,
	}
}
