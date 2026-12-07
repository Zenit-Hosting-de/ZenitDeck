-- Firewall templates and applies (migration 00009, panel/internal/firewall).

-- name: InsertFirewallTemplate :one
INSERT INTO firewall_templates (id, name, description, ruleset, created_by, updated_by)
VALUES (sqlc.arg(id), sqlc.arg(name), sqlc.arg(description), sqlc.arg(ruleset), sqlc.arg(created_by), sqlc.arg(created_by))
RETURNING *;

-- name: GetFirewallTemplate :one
SELECT * FROM firewall_templates WHERE id = $1;

-- name: GetFirewallTemplateByName :one
SELECT * FROM firewall_templates WHERE name = $1;

-- name: ListFirewallTemplates :many
SELECT * FROM firewall_templates ORDER BY name;

-- name: CountFirewallTemplates :one
SELECT count(*) FROM firewall_templates;

-- name: UpdateFirewallTemplate :one
UPDATE firewall_templates
SET name = sqlc.arg(name), description = sqlc.arg(description), ruleset = sqlc.arg(ruleset),
    updated_by = sqlc.arg(updated_by), updated_at = now()
WHERE id = sqlc.arg(id)
RETURNING *;

-- name: DeleteFirewallTemplate :one
DELETE FROM firewall_templates WHERE id = $1 RETURNING *;

-- name: InsertFirewallApply :one
INSERT INTO firewall_applies (id, server_id, ruleset, ruleset_hash, previous_ruleset, template_name, warnings,
                              rollback_after_seconds, job_id, reverts_apply_id, created_by, created_by_user_id)
VALUES (sqlc.arg(id), sqlc.arg(server_id), sqlc.arg(ruleset), sqlc.arg(ruleset_hash), sqlc.narg(previous_ruleset),
        sqlc.arg(template_name), sqlc.arg(warnings), sqlc.arg(rollback_after_seconds), sqlc.narg(job_id),
        sqlc.narg(reverts_apply_id), sqlc.arg(created_by), sqlc.narg(created_by_user_id))
RETURNING *;

-- name: GetFirewallApply :one
SELECT * FROM firewall_applies WHERE id = $1;

-- name: ListFirewallApplies :many
-- Newest first (ids are UUIDv7).
SELECT * FROM firewall_applies WHERE server_id = sqlc.arg(server_id) ORDER BY id DESC LIMIT sqlc.arg(max_rows);

-- name: GetActiveFirewallApply :one
SELECT * FROM firewall_applies WHERE server_id = $1 AND state IN ('planned', 'applied');

-- name: GetLatestConfirmedFirewallApply :one
SELECT * FROM firewall_applies WHERE server_id = $1 AND state = 'confirmed' ORDER BY id DESC LIMIT 1;

-- name: MarkFirewallApplyApplied :execrows
UPDATE firewall_applies
SET state = 'applied', rollback_deadline = sqlc.arg(rollback_deadline),
    previous_ruleset = COALESCE(sqlc.narg(previous_ruleset), previous_ruleset),
    applied_at = now(), updated_at = now()
WHERE id = sqlc.arg(id) AND state = 'planned';

-- name: SetFirewallApplyPrevious :exec
UPDATE firewall_applies SET previous_ruleset = sqlc.narg(previous_ruleset), updated_at = now()
WHERE id = sqlc.arg(id) AND state = 'planned';

-- name: FinishFirewallApply :execrows
-- Moves an apply into a final state, only from one of the given states.
UPDATE firewall_applies
SET state = sqlc.arg(state), error = sqlc.arg(error), finished_at = now(), updated_at = now()
WHERE id = sqlc.arg(id) AND state = ANY(sqlc.arg(from_states)::text[]);

-- name: SetFirewallApplyError :exec
UPDATE firewall_applies SET error = sqlc.arg(error), updated_at = now() WHERE id = sqlc.arg(id);

-- name: ListUnfinishedFirewallApplies :many
-- Applies a crashed panel instance left behind (job failed, state not final).
SELECT * FROM firewall_applies WHERE state IN ('planned', 'applied') ORDER BY id;
