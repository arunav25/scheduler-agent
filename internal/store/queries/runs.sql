-- name: CreateThread :one
INSERT INTO threads (created_at) VALUES ($1) RETURNING id;

-- name: DeleteThreadIfIdle :execrows
DELETE FROM threads t
WHERE t.id = $1
  AND NOT EXISTS (SELECT 1 FROM runs r WHERE r.thread_id = t.id AND r.status IN ('running', 'waiting_approval'));

-- name: ThreadExists :one
SELECT EXISTS (SELECT 1 FROM threads WHERE id = $1);

-- name: InsertRun :one
INSERT INTO runs (thread_id, status, created_at, updated_at)
VALUES ($1, 'running', $2, $2)
RETURNING *;

-- name: GetRun :one
SELECT * FROM runs WHERE id = $1;

-- name: GetRunForUpdate :one
SELECT * FROM runs WHERE id = $1 FOR UPDATE;

-- name: GetActiveRun :one
SELECT * FROM runs WHERE thread_id = $1 AND status IN ('running', 'waiting_approval');

-- name: SetRunStatus :exec
UPDATE runs SET status = $2, error = $3, updated_at = $4 WHERE id = $1;

-- name: NextStepSeq :one
SELECT (COALESCE(max(seq), 0) + 1)::int FROM run_steps WHERE run_id = $1;

-- name: InsertStep :one
INSERT INTO run_steps (run_id, seq, kind, payload, created_at)
VALUES ($1, $2, $3, $4, $5)
RETURNING *;

-- name: ListSteps :many
SELECT * FROM run_steps WHERE run_id = $1 ORDER BY seq;

-- name: ListThreadSteps :many
SELECT s.* FROM run_steps s JOIN runs r ON r.id = s.run_id
WHERE r.thread_id = $1
ORDER BY s.id;

-- name: ListRunningRuns :many
SELECT * FROM runs WHERE status = 'running' ORDER BY created_at, id;

-- name: GetLastRun :one
SELECT r.* FROM runs r JOIN run_steps s ON s.run_id = r.id
WHERE r.thread_id = $1 ORDER BY s.id DESC LIMIT 1;

-- name: ListThreadStepsAfter :many
SELECT s.* FROM run_steps s JOIN runs r ON r.id = s.run_id
WHERE r.thread_id = $1 AND s.id > $2
ORDER BY s.id;
