-- +goose Up
-- +goose StatementBegin

-- When a deployment's image was handed to the cluster, and the user that image
-- runs as. Together they are what a rollback needs to know.
--
-- applied_at is recorded because status does not say it. A deployment replaced
-- while it was still building is 'superseded', like one that served for a month,
-- and its row names the image it was going to replace.
ALTER TABLE deployments ADD COLUMN applied_at timestamptz;
ALTER TABLE deployments ADD COLUMN run_as_user bigint NOT NULL DEFAULT 0;

-- What can be told from the rows there are. A build that succeeded and whose
-- image is the one on the row got at least as far as the release command, which
-- is close enough: the alternative is no rollback until two more deploys.
--
-- The user is the app's present one. It is a guess for older images, and right
-- for every app whose Dockerfile has not changed its USER.
UPDATE deployments d
SET applied_at  = COALESCE(d.finished_at, d.started_at),
    run_as_user = a.run_as_user
FROM apps a
WHERE a.id = d.app_id
  AND d.image <> 'ozymandis.invalid/not-built-yet:pending'
  AND (
    d.status = 'active'
    OR (d.status = 'superseded' AND a.source <> 'git')
    OR (d.status = 'superseded' AND EXISTS (
      SELECT 1 FROM builds b
      WHERE b.deployment_id = d.id AND b.status = 'succeeded' AND b.image = d.image
    ))
  );

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE deployments DROP COLUMN run_as_user;
ALTER TABLE deployments DROP COLUMN applied_at;
-- +goose StatementEnd
