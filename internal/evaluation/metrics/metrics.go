// Package metrics is the Metrics Calculator (COMP-029) of the CTX-005 Quality
// Evaluation bounded context. It aggregates the per-question outcomes captured by
// the Evaluation Runner (COMP-028) into the FR-021 metrics suite by comparing the
// actual retrieved/cited sources and asserted answer facts against each
// question's expected sources and expected facts.
//
// It is pure, string-based and dependency-free (it never imports the domain set
// or runner packages), so it is trivially unit-testable against a known
// expected-vs-actual fixture.
package metrics

import "strings"

// Outcome is one question's expected-vs-actual record. Source and fact values are
// compared by their trimmed, case-sensitive string form (the runner is
// responsible for normalising references into a comparable shape, e.g. file
// paths or chunk IDs).
type Outcome struct {
	// Failed marks a question whose evaluation could not be completed (e.g. a
	// retrieval timeout — AC-064). Failed outcomes are counted but excluded from
	// every rate/quality metric and from latency/cost aggregation.
	Failed bool

	// ExpectsNoAnswer marks a question whose correct behaviour is to abstain. Such
	// questions are scored only by no_answer_accuracy (plus latency/cost); they are
	// excluded from retrieval/citation/groundedness metrics, which measure the
	// quality of an answer that should not have been produced.
	ExpectsNoAnswer bool
	// PredictedNoAnswer is whether the pipeline actually abstained on the question.
	PredictedNoAnswer bool

	// ExpectedSources / RetrievedSources / CitedSources are reference strings.
	ExpectedSources  []string
	RetrievedSources []string
	CitedSources     []string

	// ExpectedFacts / AnswerFacts are claim strings for groundedness scoring.
	ExpectedFacts []string
	AnswerFacts   []string

	// LatencyMS is the end-to-end answer latency for the question.
	LatencyMS float64
	// EmbeddingCostUSD is the embedding/LLM cost attributed to the question.
	EmbeddingCostUSD float64
}

// Inputs is the full set of per-question outcomes for one run plus the run-level
// figures the evaluation context cannot derive itself (NFR-007: it must not reach
// into the ingestion context). IndexingTimeMS and any externally-measured cost
// are supplied by the composition root.
type Inputs struct {
	Outcomes       []Outcome
	IndexingTimeMS float64
}

// Metrics is the FR-021 metrics suite reported by EvaluationCompleted (EVT-019).
// All rate metrics are in [0,1]; latency is milliseconds; cost is USD.
type Metrics struct {
	RetrievalPrecision float64 `json:"retrieval_precision"`
	RetrievalRecall    float64 `json:"retrieval_recall"`
	AnswerGroundedness float64 `json:"answer_groundedness"`
	CitationAccuracy   float64 `json:"citation_accuracy"`
	HallucinationRate  float64 `json:"hallucination_rate"`
	NoAnswerAccuracy   float64 `json:"no_answer_accuracy"`
	AvgLatencyMS       float64 `json:"avg_latency_ms"`
	IndexingTimeMS     float64 `json:"indexing_time_ms"`
	EmbeddingCostUSD   float64 `json:"embedding_cost_usd"`

	// Run accounting (not part of FR-021's named metrics but carried for the
	// partial-results contract, AC-064).
	QuestionsTotal     int `json:"questions_total"`
	QuestionsEvaluated int `json:"questions_evaluated"`
	QuestionsFailed    int `json:"questions_failed"`
}

// Calculate aggregates the per-question outcomes into the metrics suite.
//
// Retrieval precision/recall/citation/groundedness are macro-averaged over the
// questions for which they are defined (a question that retrieved nothing does
// not contribute to precision; an abstain-expected or failed question is excluded
// entirely). Groundedness additionally requires ground-truth facts: ExpectedFacts
// is OPTIONAL, so a question that asserts facts but carries no expected facts is
// skipped from the groundedness average (you cannot measure groundedness without
// ground truth), mirroring how empty retrieved/cited are already skipped.
//
// hallucination_rate is the ANSWER-LEVEL fraction (FR-021): answered questions
// WITH ground truth that contain at least one unsupported fact, over all answered
// questions WITH ground truth. An "unsupported fact" is an AnswerFact not found in
// ExpectedFacts (the same matching used for groundedness). Questions without
// ExpectedFacts are not measurable and excluded from both numerator and
// denominator.
//
// no_answer_accuracy is the fraction of evaluated questions whose abstain
// decision matched expectation.
func Calculate(in Inputs) Metrics {
	m := Metrics{
		IndexingTimeMS: in.IndexingTimeMS,
		QuestionsTotal: len(in.Outcomes),
	}

	var (
		precSum, precN     float64
		recSum, recN       float64
		citSum, citN       float64
		groundSum, groundN float64
		hallUnsupported    float64 // answered+grounded questions with >=1 unsupported fact
		hallN              float64 // answered+grounded questions (the denominator)
		noAnsCorrect       float64
		noAnsN             float64
		latSum, latN       float64
		costSum            float64
		evaluated          int
	)

	for _, o := range in.Outcomes {
		if o.Failed {
			m.QuestionsFailed++
			continue
		}
		evaluated++
		costSum += o.EmbeddingCostUSD
		latSum += o.LatencyMS
		latN++

		// no_answer_accuracy is defined for every evaluated question: did the
		// pipeline's abstain decision match the dataset's expectation?
		noAnsN++
		if o.PredictedNoAnswer == o.ExpectsNoAnswer {
			noAnsCorrect++
		}

		// Retrieval/citation/groundedness measure the quality of an answer that was
		// supposed to be produced; skip abstain-expected questions.
		if o.ExpectsNoAnswer {
			continue
		}

		expected := toSet(o.ExpectedSources)

		if n := len(o.RetrievedSources); n > 0 {
			hit := countIn(o.RetrievedSources, expected)
			precSum += float64(hit) / float64(n)
			precN++
		}
		// Recall denominator is the DISTINCT expected-source count so a question
		// that lists the same ref twice is not penalised (matchedDistinct dedups
		// the numerator too).
		if expSet := toSet(o.ExpectedSources); len(expSet) > 0 {
			matched := matchedDistinct(o.ExpectedSources, toSet(o.RetrievedSources))
			recSum += float64(matched) / float64(len(expSet))
			recN++
		}
		if n := len(o.CitedSources); n > 0 {
			hit := countIn(o.CitedSources, expected)
			citSum += float64(hit) / float64(n)
			citN++
		}
		// Groundedness/hallucination require BOTH asserted facts and ground-truth
		// facts. ExpectedFacts is optional; without it the question is not
		// measurable and contributes to neither metric.
		if nf := len(o.AnswerFacts); nf > 0 && len(o.ExpectedFacts) > 0 {
			grounded := countIn(o.AnswerFacts, toSet(o.ExpectedFacts))
			groundSum += float64(grounded) / float64(nf)
			groundN++

			hallN++
			if grounded < nf { // at least one asserted fact is unsupported
				hallUnsupported++
			}
		}
	}

	m.QuestionsEvaluated = evaluated
	m.RetrievalPrecision = safeAvg(precSum, precN)
	m.RetrievalRecall = safeAvg(recSum, recN)
	m.CitationAccuracy = safeAvg(citSum, citN)
	m.AnswerGroundedness = safeAvg(groundSum, groundN)
	m.HallucinationRate = safeAvg(hallUnsupported, hallN)
	m.NoAnswerAccuracy = safeAvg(noAnsCorrect, noAnsN)
	m.AvgLatencyMS = safeAvg(latSum, latN)
	m.EmbeddingCostUSD = costSum
	return m
}

// toSet builds a membership set of trimmed, non-empty references.
func toSet(refs []string) map[string]struct{} {
	set := make(map[string]struct{}, len(refs))
	for _, r := range refs {
		r = strings.TrimSpace(r)
		if r != "" {
			set[r] = struct{}{}
		}
	}
	return set
}

// countIn counts how many of items are present in set (slot-wise; duplicates in
// items each count, which is the correct denominator for precision/accuracy).
func countIn(items []string, set map[string]struct{}) int {
	n := 0
	for _, it := range items {
		if _, ok := set[strings.TrimSpace(it)]; ok {
			n++
		}
	}
	return n
}

// matchedDistinct counts how many distinct expected references appear in set
// (the numerator for recall: distinct ground-truth sources retrieved).
func matchedDistinct(expected []string, set map[string]struct{}) int {
	seen := make(map[string]struct{}, len(expected))
	n := 0
	for _, e := range expected {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		if _, dup := seen[e]; dup {
			continue
		}
		seen[e] = struct{}{}
		if _, ok := set[e]; ok {
			n++
		}
	}
	return n
}

func safeAvg(sum, n float64) float64 {
	if n == 0 {
		return 0
	}
	return sum / n
}
