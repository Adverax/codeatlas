-- 0009_evaluation.up.sql
-- CTX-005 Quality Evaluation (AGG-006 EvaluationSet), COMP-027/028/029, FR-021.
--
-- A project-scoped evaluation dataset: evaluation_sets hold questions, each with
-- expected sources (INV-014, enforced both in the domain aggregate and by a
-- CHECK here) and expected answer facts. RunEvaluation records a row in
-- evaluation_runs plus one evaluation_results row per question (capturing the
-- retrieved/cited sources and the answer), and stamps the EVT-019 metrics suite
-- onto the run. All rows are project-scoped via the owning set's project_id.

CREATE TABLE IF NOT EXISTS evaluation_sets (
    id         UUID         PRIMARY KEY,
    project_id UUID         NOT NULL,
    name       TEXT         NOT NULL,
    created_at TIMESTAMPTZ  NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ  NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_evaluation_sets_project
    ON evaluation_sets (project_id);

CREATE TABLE IF NOT EXISTS evaluation_questions (
    id                UUID        PRIMARY KEY,
    set_id            UUID        NOT NULL REFERENCES evaluation_sets (id) ON DELETE CASCADE,
    prompt            TEXT        NOT NULL,
    -- INV-014: each question must carry at least one expected_source. Stored as a
    -- JSONB array of {kind, reference}; the CHECK rejects an empty array so the
    -- invariant holds at the database boundary as well as in the aggregate.
    expected_sources  JSONB       NOT NULL,
    expected_facts    JSONB       NOT NULL DEFAULT '[]'::jsonb,
    expects_no_answer BOOLEAN     NOT NULL DEFAULT FALSE,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT evaluation_questions_expected_source_required
        CHECK (jsonb_typeof(expected_sources) = 'array'
               AND jsonb_array_length(expected_sources) >= 1)
);

CREATE INDEX IF NOT EXISTS idx_evaluation_questions_set
    ON evaluation_questions (set_id);

CREATE TABLE IF NOT EXISTS evaluation_runs (
    id                  UUID        PRIMARY KEY,
    set_id              UUID        NOT NULL REFERENCES evaluation_sets (id) ON DELETE CASCADE,
    project_id          UUID        NOT NULL,
    -- Runs are persisted only after completion, so status is always 'completed'.
    status              TEXT        NOT NULL,
    CONSTRAINT evaluation_runs_status_completed CHECK (status = 'completed'),
    partial             BOOLEAN     NOT NULL DEFAULT FALSE,
    questions_total     INTEGER     NOT NULL DEFAULT 0,
    questions_failed    INTEGER     NOT NULL DEFAULT 0,
    -- The FR-021 metrics suite (EVT-019 payload), stamped on completion.
    metrics             JSONB,
    started_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    completed_at        TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_evaluation_runs_set
    ON evaluation_runs (set_id);

CREATE INDEX IF NOT EXISTS idx_evaluation_runs_project
    ON evaluation_runs (project_id);

CREATE TABLE IF NOT EXISTS evaluation_results (
    id                UUID        PRIMARY KEY,
    run_id            UUID        NOT NULL REFERENCES evaluation_runs (id) ON DELETE CASCADE,
    question_id       UUID        NOT NULL,
    retrieved_sources JSONB       NOT NULL DEFAULT '[]'::jsonb,
    cited_sources     JSONB       NOT NULL DEFAULT '[]'::jsonb,
    answer_text       TEXT        NOT NULL DEFAULT '',
    answer_facts      JSONB       NOT NULL DEFAULT '[]'::jsonb,
    no_answer         BOOLEAN     NOT NULL DEFAULT FALSE,
    latency_ms        DOUBLE PRECISION NOT NULL DEFAULT 0,
    embedding_cost_usd DOUBLE PRECISION NOT NULL DEFAULT 0,
    failed            BOOLEAN     NOT NULL DEFAULT FALSE,
    error             TEXT        NOT NULL DEFAULT '',
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_evaluation_results_run
    ON evaluation_results (run_id);
