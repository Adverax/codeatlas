-- 0003_projects.up.sql
-- CTX-001 Project Management schema (AGG-001 Project + RepositoryConnection).
-- Owns the workspace lifecycle and the per-project configuration (exclusion
-- rules, LLM data policy). Repository PATs are stored encrypted at rest
-- (encrypted_token BYTEA) — never in plaintext (FR-001, NFR-005).

CREATE TABLE IF NOT EXISTS projects (
    id              UUID        PRIMARY KEY,
    name            TEXT        NOT NULL,
    organization_id TEXT        NOT NULL,
    owner_user_id   TEXT        NOT NULL,
    repository_url  TEXT        NOT NULL DEFAULT '',
    status          TEXT        NOT NULL DEFAULT 'pending',   -- pending|indexing|indexed|failed
    llm_data_policy TEXT        NOT NULL DEFAULT 'allow_external_llm',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT projects_status_chk
        CHECK (status IN ('pending', 'indexing', 'indexed', 'failed')),
    CONSTRAINT projects_llm_policy_chk
        CHECK (llm_data_policy IN ('allow_external_llm', 'deny_external_llm', 'mask_sensitive_data'))
);

CREATE INDEX IF NOT EXISTS idx_projects_organization
    ON projects (organization_id);

CREATE TABLE IF NOT EXISTS repository_connections (
    project_id      UUID        PRIMARY KEY REFERENCES projects (id) ON DELETE CASCADE,
    repository_url  TEXT        NOT NULL,
    branch          TEXT        NOT NULL DEFAULT '',
    encrypted_token BYTEA       NOT NULL,                     -- AES-256-GCM (nonce||ciphertext)
    connected_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS project_exclusion_rules (
    project_id     UUID        PRIMARY KEY REFERENCES projects (id) ON DELETE CASCADE,
    patterns       JSONB       NOT NULL DEFAULT '[]'::jsonb,
    configured_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
