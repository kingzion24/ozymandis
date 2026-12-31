-- +goose Up
-- +goose StatementBegin

-- The commit a push or a poll last tried to deploy, when, and how many times.
--
-- Not last_deployed_sha, because trying a commit is not deploying it. That
-- column used to be written before the build started, so a build that failed for
-- a passing reason left the app on the old version with its commit recorded as
-- done, and nothing tried again.
--
-- attempt_count is 0 when attempted_sha needs no further try: nothing has been
-- attempted, or what went live was a newer commit that contains it.
--
-- Existing values of last_deployed_sha stay as they are. Some name a commit that
-- failed, and there is no telling which.
ALTER TABLE apps ADD COLUMN attempted_sha text NOT NULL DEFAULT '';
ALTER TABLE apps ADD COLUMN attempted_at timestamptz;
ALTER TABLE apps ADD COLUMN attempt_count integer NOT NULL DEFAULT 0;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE apps DROP COLUMN attempt_count;
ALTER TABLE apps DROP COLUMN attempted_at;
ALTER TABLE apps DROP COLUMN attempted_sha;
-- +goose StatementEnd
