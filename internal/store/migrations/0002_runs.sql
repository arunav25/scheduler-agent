-- Threads, runs, run steps and approvals. The database enforces the invariants.
-- All instants are timestamptz (UTC). A draft's own times and IANA zone live in its details.

CREATE TABLE threads (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    created_at timestamptz NOT NULL
);

CREATE TABLE runs (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    thread_id  uuid NOT NULL REFERENCES threads (id) ON DELETE CASCADE,
    status     text NOT NULL CHECK (status IN ('running', 'waiting_approval', 'completed', 'failed')),
    error      text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL
);

-- One active run per thread.
CREATE UNIQUE INDEX runs_one_active_per_thread ON runs (thread_id)
    WHERE status IN ('running', 'waiting_approval');

-- Payload is json, not jsonb: it reads back byte for byte and accepts \u0000 in text.
CREATE TABLE run_steps (
    id         bigint GENERATED ALWAYS AS IDENTITY UNIQUE,
    run_id     uuid NOT NULL REFERENCES runs (id) ON DELETE CASCADE,
    seq        integer NOT NULL CHECK (seq >= 1),
    kind       text NOT NULL CHECK (kind IN ('user_message', 'assistant_message', 'model_reply', 'tool_call', 'tool_result')),
    payload    json NOT NULL,
    created_at timestamptz NOT NULL,
    PRIMARY KEY (run_id, seq)
);

CREATE TABLE approvals (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    run_id          uuid NOT NULL REFERENCES runs (id) ON DELETE CASCADE,
    action          text NOT NULL CHECK (action IN ('create', 'move', 'cancel')),
    details         jsonb NOT NULL,
    draft_hash      text NOT NULL,
    idempotency_key text NOT NULL UNIQUE,
    status          text NOT NULL CHECK (status IN ('pending', 'approved', 'rejected', 'superseded', 'committed', 'failed')),
    superseded_by   uuid REFERENCES approvals (id) ON DELETE SET NULL,
    created_at      timestamptz NOT NULL,
    decided_at      timestamptz
);

-- At most one pending draft per run.
CREATE UNIQUE INDEX approvals_one_pending_per_run ON approvals (run_id)
    WHERE status = 'pending';
