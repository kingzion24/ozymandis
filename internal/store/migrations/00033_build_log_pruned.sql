-- +goose Up
-- When a build's log was removed for its age. Kept beside the empty log, which
-- would otherwise read as a build that printed nothing.
ALTER TABLE builds ADD COLUMN log_pruned_at timestamptz;

-- +goose Down
ALTER TABLE builds DROP COLUMN log_pruned_at;
