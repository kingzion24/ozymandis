-- Images nothing may remove: what any app runs or would run next, what a
-- deployment has live or is working on, and what each app's last few versions
-- were, so that they can be rolled back to. Not owner-scoped: one registry holds
-- every team's images, and "in use" is a question about all of them.
-- name: ListKeptImages :many
SELECT image FROM apps
UNION
SELECT image FROM deployments WHERE status IN ('active', 'running')
UNION
SELECT b.image FROM builds b
JOIN deployments d ON d.id = b.deployment_id
WHERE b.image <> '' AND d.status IN ('active', 'running')
UNION
SELECT recent.image FROM (
    SELECT image, row_number() OVER (PARTITION BY app_id ORDER BY applied_at DESC) AS nth
    FROM deployments
    WHERE applied_at IS NOT NULL
) recent
WHERE recent.nth <= @keep::integer;

-- Images this install pushed and has not removed, kept or not. From the builds'
-- own records and never from a listing of the registry, so an image that
-- something else put there is not in it.
-- name: ListPushedImages :many
SELECT b.image FROM builds b
JOIN deployments d ON d.id = b.deployment_id
WHERE b.image <> '' AND d.image_pruned_at IS NULL
UNION
SELECT image FROM pending_image_deletions
ORDER BY 1;

-- Whether the app an image was built for is building another. Its result could
-- turn out to be the same image under another name.
-- name: ImageHasBuildRunning :one
SELECT EXISTS (
    SELECT 1 FROM builds b
    JOIN builds r ON r.app_id = b.app_id
    WHERE b.image = @image AND r.status = 'running'
);

-- name: MarkImagePruned :exec
UPDATE deployments d SET image_pruned_at = now()
WHERE d.image_pruned_at IS NULL
  AND (d.image = @image OR EXISTS (
      SELECT 1 FROM builds b WHERE b.deployment_id = d.id AND b.image = @image));

-- name: DropPendingImageDeletion :exec
DELETE FROM pending_image_deletions WHERE image = @image;

-- name: QueueAppImageDeletions :exec
INSERT INTO pending_image_deletions (image)
SELECT DISTINCT b.image FROM builds b
JOIN deployments d ON d.id = b.deployment_id
WHERE b.owner_id = @owner_id AND b.app_id = @app_id
  AND b.image <> '' AND d.image_pruned_at IS NULL
ON CONFLICT DO NOTHING;
