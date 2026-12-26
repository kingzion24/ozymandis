-- +goose Up
-- When a deployment's image was removed from the registry, which is when it stops
-- being something to roll back to.
ALTER TABLE deployments ADD COLUMN image_pruned_at timestamptz;

-- Images of apps that have been deleted. The rows that named them went with the
-- app, and without this nothing would know that they are there to remove.
CREATE TABLE pending_image_deletions (
    image     text        PRIMARY KEY,
    queued_at timestamptz NOT NULL DEFAULT now()
);

-- +goose Down
DROP TABLE pending_image_deletions;
ALTER TABLE deployments DROP COLUMN image_pruned_at;
