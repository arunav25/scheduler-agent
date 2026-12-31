-- name: InsertApproval :one
INSERT INTO approvals (run_id, action, details, draft_hash, idempotency_key, status, created_at)
VALUES ($1, $2, $3, $4, $5, 'pending', $6)
RETURNING *;

-- name: GetApproval :one
SELECT * FROM approvals WHERE id = $1;

-- name: GetPendingApproval :one
SELECT * FROM approvals WHERE run_id = $1 AND status = 'pending';

-- name: ListApprovedApprovals :many
SELECT * FROM approvals WHERE status = 'approved' ORDER BY decided_at, id;

-- name: ApproveApproval :execrows
UPDATE approvals SET status = 'approved', decided_at = $3
WHERE id = $1 AND status = 'pending' AND draft_hash = $2;

-- name: DecidePending :execrows
UPDATE approvals SET status = $2, decided_at = $3
WHERE id = $1 AND status = 'pending';

-- name: SupersedePending :execrows
UPDATE approvals SET status = 'superseded', decided_at = $2
WHERE run_id = $1 AND status = 'pending';

-- name: LinkSuperseded :exec
UPDATE approvals SET superseded_by = $2 WHERE id = $1;

-- name: FinishApproved :execrows
UPDATE approvals SET status = $2, decided_at = $3
WHERE id = $1 AND status = 'approved';

-- name: HasApprovedApproval :one
SELECT EXISTS (SELECT 1 FROM approvals WHERE run_id = $1 AND status = 'approved');
