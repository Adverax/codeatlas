package query

import (
	"regexp"
	"strings"
)

// anaphoricPronounRe matches intrinsically anaphoric pronouns ("it", "them",
// "they"): they carry no referent of their own, so their meaning always lives in
// the prior turn. Their mere presence makes a question a follow-up (FR-023).
var anaphoricPronounRe = regexp.MustCompile(`(?i)\b(it|them|they)\b`)

// danglingDeicticRe matches a determiner-style deictic ("this", "that", "these",
// "those", "its", "their", "there") only when it DANGLES at the end of the question
// — i.e. no noun follows to give it an in-sentence referent. This avoids the
// false-positive where the word is a self-contained determiner: "How does this
// project handle auth?" determines "project" and is NOT a follow-up, whereas
// "What are the risks there?" dangles and refers back to the prior turn.
var danglingDeicticRe = regexp.MustCompile(`(?i)\b(this|that|these|those|its|their|there)\b\W*$`)

// referencesPriorContext reports whether question relies on conversation context
// rather than naming its own subject (FR-023).
func referencesPriorContext(question string) bool {
	return anaphoricPronounRe.MatchString(question) || danglingDeicticRe.MatchString(question)
}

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
	refsPrior := referencesPriorContext(q)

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
