-- +goose Up
-- +goose StatementBegin

-- The branch head most recently seen, by a poll or by a webhook.
--
-- Not last_deployed_sha, because seeing a commit is not deploying it. A push
-- that touched nothing in an app's subdirectory is declined, and a poller that
-- only knew what had been deployed would find a head it did not recognise a few
-- minutes later and build it.
--
-- Empty for every existing app, on purpose: the first poll records what it finds
-- and deploys nothing, so upgrading an install starts no deploys.
ALTER TABLE apps ADD COLUMN polled_sha text NOT NULL DEFAULT '';

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE apps DROP COLUMN polled_sha;
-- +goose StatementEnd
