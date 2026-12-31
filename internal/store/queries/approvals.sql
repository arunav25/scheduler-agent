-- name: InsertApproval :one
INSERT INTO approvals (run_id, call_id, action, details, draft_hash, idempotency_key, status, created_at)
VALUES ($1, $2, $3, $4, $5, $6, 'pending', $7)
RETURNING *;

-- name: GetApproval :one
SELECT * FROM approvals WHERE id = $1;

-- name: GetOpenApproval :one
SELECT * FROM approvals WHERE run_id = $1 AND status IN ('pending', 'approved');

-- name: GetPendingApproval :one
SELECT * FROM approvals WHERE run_id = $1 AND status = 'pending';

-- name: ListApprovedApprovals :many
SELECT * FROM approvals WHERE status = 'approved' AND settled_at IS NULL ORDER BY decided_at, id;

-- name: ApproveApproval :execrows
UPDATE approvals SET status = 'approved', decided_at = $3
WHERE id = $1 AND status = 'pending' AND draft_hash = $2;

-- name: SettleApproval :execrows
UPDATE approvals
SET status = $3, settled_at = $4, decided_at = COALESCE(decided_at, $4), code = $5, reason = $6
WHERE id = $1 AND status = $2;

-- name: SupersedePending :execrows
UPDATE approvals SET status = 'superseded', decided_at = $2, settled_at = $2
WHERE run_id = $1 AND status = 'pending';

-- name: HasApprovedApproval :one
SELECT EXISTS (SELECT 1 FROM approvals WHERE run_id = $1 AND status = 'approved');
