-- name: TryLockCreation :one
SELECT pg_try_advisory_xact_lock(sqlc.arg(lock_id)::bigint)::boolean;

-- name: FindCreationReplay :one
SELECT request_hash, response_status, response_body
FROM resource_creation_replays
WHERE actor_id = $1 AND method = $2 AND resource_path = $3 AND idempotency_key = $4;

-- name: SaveCreationReplay :exec
INSERT INTO resource_creation_replays
    (actor_id, method, resource_path, idempotency_key, request_hash, response_status, response_body, expires_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, clock_timestamp() + INTERVAL '25 hours');
