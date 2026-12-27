-- Provisional migration number. Reconcile ordering with parallel work before deployment.
ALTER TABLE contents ADD COLUMN creator_id UUID REFERENCES users(id) ON DELETE SET NULL;
-- Only rows already present at upgrade are shared legacy resources.
ALTER TABLE contents ADD COLUMN legacy_shared boolean NOT NULL DEFAULT true;
ALTER TABLE contents ALTER COLUMN legacy_shared SET DEFAULT false;

CREATE TABLE resource_creation_replays (
    actor_id UUID NOT NULL,
    method TEXT NOT NULL,
    resource_path TEXT NOT NULL,
    idempotency_key UUID NOT NULL,
    request_hash BYTEA NOT NULL,
    response_status INTEGER NOT NULL,
    response_body BYTEA NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (actor_id, method, resource_path, idempotency_key)
);
