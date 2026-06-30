package metrics

import (
	"math"
	"testing"
)

const eps = 1e-9

func approx(t *testing.T, name string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > eps {
		t.Errorf("%s = %.10f, want %.10f", name, got, want)
	}
}

// TestCalculate_KnownFixture verifies the full FR-021 suite against a hand-built
// expected-vs-actual fixture whose metrics are computed by hand, so a regression
// in precision/recall/citation-accuracy/groundedness/hallucination/no-answer is
// caught.
//
// Fixture (3 evaluated + 1 failed):
//
//	Q1 (answer-expected): expected sources {a,b}; retrieved {a,c}; cited {a};
//	    answer facts {f1,f2}; expected facts {f1,f3}.
//	    precision 1/2=0.5  recall 1/2=0.5  citation 1/1=1  grounded 1/2=0.5
//	Q2 (answer-expected): expected {x}; retrieved {x,y,z}; cited {x,w};
//	    answer facts {g1}; expected facts {g1}.
//	    precision 1/3      recall 1/1=1    citation 1/2=0.5 grounded 1/1=1
//	Q3 (no-answer-expected, abstained correctly): excluded from retrieval/citation/
//	    groundedness; counts toward no_answer_accuracy + latency + cost.
//	Q4 (failed): excluded from every metric; counts toward total + failed.
//
//	precision     = (0.5 + 1/3)/2          = 0.4166666667
//	recall        = (0.5 + 1.0)/2          = 0.75
//	citation      = (1.0 + 0.5)/2          = 0.75
//	groundedness  = (0.5 + 1.0)/2          = 0.75
//	hallucination = 1 - 0.75               = 0.25
//	no_answer_acc = 3 correct / 3 evaluated = 1.0
//	avg_latency   = (100 + 200 + 50)/3     = 116.6666667
//	embed_cost    = 0.01 + 0.02 + 0.005    = 0.035
func TestCalculate_KnownFixture(t *testing.T) {
	in := Inputs{
		IndexingTimeMS: 5000,
		Outcomes: []Outcome{
			{ // Q1
				ExpectedSources:  []string{"a", "b"},
				RetrievedSources: []string{"a", "c"},
				CitedSources:     []string{"a"},
				ExpectedFacts:    []string{"f1", "f3"},
				AnswerFacts:      []string{"f1", "f2"},
				LatencyMS:        100,
				EmbeddingCostUSD: 0.01,
			},
			{ // Q2
				ExpectedSources:  []string{"x"},
				RetrievedSources: []string{"x", "y", "z"},
				CitedSources:     []string{"x", "w"},
				ExpectedFacts:    []string{"g1"},
				AnswerFacts:      []string{"g1"},
				LatencyMS:        200,
				EmbeddingCostUSD: 0.02,
			},
			{ // Q3: correctly abstained
				ExpectsNoAnswer:   true,
				PredictedNoAnswer: true,
				ExpectedSources:   []string{"q"},
				LatencyMS:         50,
				EmbeddingCostUSD:  0.005,
			},
			{ // Q4: failed (timeout) — excluded from metrics
				Failed:           true,
				ExpectedSources:  []string{"z"},
				LatencyMS:        9999,
				EmbeddingCostUSD: 1.0,
			},
		},
	}

	m := Calculate(in)

	approx(t, "retrieval_precision", m.RetrievalPrecision, (0.5+1.0/3.0)/2.0)
	approx(t, "retrieval_recall", m.RetrievalRecall, 0.75)
	approx(t, "citation_accuracy", m.CitationAccuracy, 0.75)
	approx(t, "answer_groundedness", m.AnswerGroundedness, 0.75)
	approx(t, "hallucination_rate", m.HallucinationRate, 0.25)
	approx(t, "no_answer_accuracy", m.NoAnswerAccuracy, 1.0)
	approx(t, "avg_latency_ms", m.AvgLatencyMS, (100.0+200.0+50.0)/3.0)
	approx(t, "indexing_time_ms", m.IndexingTimeMS, 5000)
	approx(t, "embedding_cost_usd", m.EmbeddingCostUSD, 0.035)

	if m.QuestionsTotal != 4 || m.QuestionsEvaluated != 3 || m.QuestionsFailed != 1 {
		t.Errorf("accounting = total %d / eval %d / failed %d, want 4/3/1",
			m.QuestionsTotal, m.QuestionsEvaluated, m.QuestionsFailed)
	}
}

// TestCalculate_NoAnswerAccuracy_MixedDecisions checks the abstention classifier:
// accuracy is the fraction of evaluated questions whose abstain decision matched
// expectation, including wrong decisions in both directions.
func TestCalculate_NoAnswerAccuracy_MixedDecisions(t *testing.T) {
	in := Inputs{Outcomes: []Outcome{
		{ExpectsNoAnswer: true, PredictedNoAnswer: true, ExpectedSources: []string{"a"}},   // correct abstain
		{ExpectsNoAnswer: false, PredictedNoAnswer: false, ExpectedSources: []string{"a"}}, // correct answer
		{ExpectsNoAnswer: true, PredictedNoAnswer: false, ExpectedSources: []string{"a"}},  // missed abstain
		{ExpectsNoAnswer: false, PredictedNoAnswer: true, ExpectedSources: []string{"a"}},  // over-abstained
	}}
	m := Calculate(in)
	approx(t, "no_answer_accuracy", m.NoAnswerAccuracy, 0.5)
}

// TestCalculate_Empty returns a zero-valued suite (no division by zero) for a run
// with no outcomes.
func TestCalculate_Empty(t *testing.T) {
	m := Calculate(Inputs{IndexingTimeMS: 42})
	if m.RetrievalPrecision != 0 || m.RetrievalRecall != 0 || m.HallucinationRate != 0 ||
		m.NoAnswerAccuracy != 0 || m.AvgLatencyMS != 0 || m.EmbeddingCostUSD != 0 {
		t.Errorf("non-zero metric on empty input: %#v", m)
	}
	approx(t, "indexing_time_ms", m.IndexingTimeMS, 42)
}
