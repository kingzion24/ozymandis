-- Every query filters by owner_id.
--
-- This is not defensive duplication of an application-level check — it is the
-- check. A handler that forgets to scope produces no rows here rather than
-- another owner's data, and sqlc makes the parameter impossible to omit
-- because the generated signature requires it.

-- name: CreateTeamRow :one
INSERT INTO teams (id, display_name, email)
VALUES ($1, $2, $3)
ON CONFLICT (id) DO UPDATE
    SET display_name = EXCLUDED.display_name,
        email        = EXCLUDED.email,
        updated_at   = now()
RETURNING *;

-- name: GetTeamRow :one
SELECT * FROM teams WHERE id = $1;

-- name: CreateApp :one
INSERT INTO apps (
    owner_id, name, namespace, image, replicas, port, source, internal,
    cpu_request, cpu_limit, memory_request, memory_limit, project_id,
    repo_url, repo_branch, repo_subdir, command
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17)
RETURNING *;

-- name: GetApp :one
SELECT * FROM apps
WHERE owner_id = $1 AND name = $2;

-- name: GetAppByID :one
SELECT * FROM apps
WHERE owner_id = $1 AND id = $2;

-- name: ListApps :many
SELECT * FROM apps
WHERE owner_id = $1
ORDER BY name;

-- name: CountApps :one
SELECT count(*) FROM apps WHERE owner_id = $1;

-- name: UpdateApp :one
UPDATE apps
SET image          = $3,
    replicas       = $4,
    port           = $5,
    cpu_request    = $6,
    cpu_limit      = $7,
    memory_request = $8,
    memory_limit   = $9,
    updated_at     = now()
WHERE owner_id = $1 AND id = $2
RETURNING *;

-- name: SetAppReplicas :one
UPDATE apps
SET replicas = $3, updated_at = now()
WHERE owner_id = $1 AND id = $2
RETURNING *;

-- name: DeleteApp :exec
DELETE FROM apps WHERE owner_id = $1 AND id = $2;

-- name: CreateDeployment :one
INSERT INTO deployments (owner_id, app_id, image, revision, status)
VALUES ($1, $2, $3, $4, $5)
RETURNING *;

-- name: SetDeploymentImage :one
-- The image a build produced, recorded on the deployment that produced it.
--
-- CreateDeployment can only store the image the app had when the deploy was
-- asked for, which for a git app is the *previous* deploy's image: the build
-- that makes the new one has not run yet. Left there, every row in the history
-- names the image it replaced, and rolling back to what a row says would
-- redeploy the wrong one.
UPDATE deployments
SET image = $3
WHERE owner_id = $1 AND id = $2
RETURNING *;

-- name: MarkDeploymentApplied :exec
-- That the cluster accepted this deployment's image, whatever happened next.
-- The only evidence that the image was ever live, so rollback goes by it.
UPDATE deployments
SET applied_at = now(), run_as_user = @run_as_user
WHERE owner_id = @owner_id AND id = @id;

-- name: PreviousDeployment :one
-- What a rollback with no target goes back to: the last deployment that put a
-- different image live. One marked failed was applied and never came up, so it is
-- not a version anybody wants back.
SELECT * FROM deployments
WHERE owner_id = @owner_id AND app_id = @app_id
  AND applied_at IS NOT NULL AND status <> 'failed' AND image <> @current_image
  AND image_pruned_at IS NULL
ORDER BY applied_at DESC
LIMIT 1;

-- name: AppHasRunningDeployment :one
-- Whether a deploy of this app is in flight — building, releasing or applying.
SELECT EXISTS (
    SELECT 1 FROM deployments
    WHERE owner_id = @owner_id AND app_id = @app_id AND status = 'running'
);

-- name: FailStaleDeployments :many
-- Deployments still claiming to run long after any deploy could be. Not
-- owner-scoped, for the reason ListRunningBuilds is not: this is the platform
-- settling its own records.
--
-- A deploy is driven by a goroutine, and one that dies mid-flight — a restart
-- during the release command or the apply — leaves its row on 'running' with
-- nothing left to finish it. One with a build still running is left to the
-- build reconciler, which can ask the cluster what became of it.
UPDATE deployments d
SET status = 'failed', message = @message, finished_at = now()
WHERE d.status = 'running'
  AND d.started_at < @started_before
  AND NOT EXISTS (
      SELECT 1 FROM builds b
      WHERE b.deployment_id = d.id AND b.status = 'running'
  )
RETURNING d.id, d.owner_id, d.app_id;

-- name: FailActiveDeployment :execrows
-- Takes back an 'active' that turned out not to be true: the deploy was
-- applied and the new version never took over. Only while the row is still
-- active — a deployment something newer has since retired is that one's to
-- describe, not this one's.
UPDATE deployments
SET status = 'failed', message = @message
WHERE owner_id = @owner_id AND id = @id AND status = 'active';

-- name: FinishDeployment :one
-- Only a deployment that is still running can be finished.
--
-- A retired row has to stay retired. Two deploys of one app overlap whenever a
-- redeploy starts while an earlier build is still going, and the older
-- goroutine reaching this line last would otherwise flip its superseded row
-- back to 'active' — leaving an app with two active deployments, one of which
-- names an image nobody is running.
--
-- Returns no row when it matched nothing, which the caller reads as "something
-- newer took over" rather than as a failure.
UPDATE deployments
SET status = $3, message = $4, finished_at = now()
WHERE owner_id = $1 AND id = $2 AND status = 'running'
RETURNING *;

-- name: ListDeployments :many
-- Joined to apps for the source, which the deployment row does not carry.
--
-- Correct for old rows as well as new ones: apps.source is written by
-- CreateApp and by nothing else, so an app's source cannot have been anything
-- different when an earlier deployment ran.
SELECT d.*, a.source AS app_source, a.image AS app_image
FROM deployments d
JOIN apps a ON a.id = d.app_id AND a.owner_id = d.owner_id
WHERE d.owner_id = $1 AND d.app_id = $2
ORDER BY d.started_at DESC
LIMIT $3;

-- name: ListRecentDeployments :many
-- Joined to apps so the activity feed can name the workload without a second
-- round trip per row. The join is on app_id AND owner_id: joining on app_id
-- alone would be correct today and wrong the moment more than one owner exists.
SELECT d.*, a.name AS app_name, a.namespace AS app_namespace, a.source AS app_source
FROM deployments d
JOIN apps a ON a.id = d.app_id AND a.owner_id = d.owner_id
WHERE d.owner_id = $1
ORDER BY d.started_at DESC
LIMIT $2;

-- name: DeployActivity :many
-- Deploys per day and outcome, for the overview chart.
--
-- Counted in the database rather than by reading rows and tallying them in Go:
-- a busy month is thousands of deployments, and none of them are wanted here
-- except as a number.
--
-- Days with no deploys are absent from this result. The caller fills them in;
-- see app.DeployActivity for why that cannot be skipped.
SELECT date_trunc('day', started_at)::timestamptz AS day,
       status,
       count(*)::bigint AS total
FROM deployments
WHERE owner_id = $1 AND started_at >= $2
GROUP BY 1, 2
ORDER BY 1;

-- name: SetAppHealth :one
UPDATE apps
SET health_path     = @health_path,
    health_liveness = @health_liveness,
    updated_at      = now()
WHERE owner_id = @owner_id AND id = @id
RETURNING *;

-- name: SetAppCommand :one
UPDATE apps
SET command    = @command,
    updated_at = now()
WHERE owner_id = @owner_id AND id = @id
RETURNING *;

-- Both together, because they are one decision.
--
-- A port is what traffic is routed to and internal is whether any is routed at
-- all; setting one without the other produces states nobody asked for — an
-- internal app that just acquired a port, or a public app whose port was
-- cleared and which therefore has a hostname routing to nothing. The caller
-- passes both and the pair is written atomically.
--
-- Narrow rather than reusing UpdateApp, which also carries image and replicas.
-- Those belong to the deploy and the scale paths respectively, and a query that
-- can write all five is one that will eventually write a stale image while
-- changing a port.
-- name: SetAppService :one
UPDATE apps
SET port       = @port,
    internal   = @internal,
    updated_at = now()
WHERE owner_id = @owner_id AND id = @id
RETURNING *;

-- Empty string, not null, means "fall back to the namespace default" — the
-- same convention Create writes and the orchestrator already reads, so a
-- cleared field behaves identically whether it was never set or set and then
-- cleared.
-- name: SetAppResources :one
UPDATE apps
SET cpu_request    = @cpu_request,
    cpu_limit      = @cpu_limit,
    memory_request = @memory_request,
    memory_limit   = @memory_limit,
    updated_at     = now()
WHERE owner_id = @owner_id AND id = @id
RETURNING *;

-- name: SetAppNetworking :execrows
UPDATE apps
SET https_only = @https_only, cname_only = @cname_only, updated_at = now()
WHERE owner_id = @owner_id AND name = @name;

-- Retires the deployments a new one replaces.
--
-- Only rows that never reached a terminal state: a finished deployment already
-- says what happened to it, and rewriting that would lose the difference
-- between one that was replaced and one that failed.
-- name: SupersedeDeployments :execrows
UPDATE deployments
SET status = 'superseded', finished_at = COALESCE(finished_at, now())
WHERE owner_id = @owner_id AND app_id = @app_id
  AND status IN ('running', 'active');

-- name: GetDeployment :one
SELECT * FROM deployments
WHERE owner_id = @owner_id AND id = @id;

-- name: SetBuiltImage :one
-- The image a build produced. Separate from UpdateApp because a build sets
-- only this: the replicas and limits a person configured are not a build's to
-- overwrite, and passing them through would make every build a chance to.
--
-- Written only while the deployment that produced it is still current. Both
-- halves of an overlapping pair finish by writing this column, in completion
-- order rather than start order, so without the guard an app is left recorded
-- as running the older build while its own newest deployment row names the
-- newer one. That is a rollback menu offering an image nobody is running.
-- beginDeployment already retires the earlier deployment; this is what makes
-- the retirement bite.
--
-- Guarded here rather than checked in Go because a check and a write are two
-- statements, and the whole problem is what happens between two statements.
--
-- The nil id is the case where CreateDeployment itself failed and the deploy
-- went ahead without history. There is nothing that could have superseded it,
-- so the image is written rather than silently dropped.
-- Every column qualified: the correlated subquery puts two tables in scope,
-- and a bare owner_id is then ambiguous rather than merely unclear.
UPDATE apps
SET image = @image, updated_at = now()
WHERE apps.owner_id = @owner_id AND apps.id = @id
  AND (
    @deployment_id::uuid = '00000000-0000-0000-0000-000000000000'::uuid
    OR EXISTS (
      SELECT 1 FROM deployments d
      WHERE d.id = @deployment_id AND d.owner_id = apps.owner_id
        AND d.app_id = apps.id AND d.status = 'running'
    )
  )
RETURNING *;

-- name: DeploymentIsCurrent :one
-- Whether this deployment is still the one that should be acting.
--
-- For the steps that cannot be folded into a single statement: running a
-- release command and applying to the cluster. Checking immediately before
-- each does not make them atomic, but it closes the window from "the length of
-- a build" — minutes — to the microseconds between this query and the next
-- call, which is the difference between a race that happens and one that does
-- not.
--
-- True for the nil id, for the reason given on SetBuiltImage.
SELECT (
  @id::uuid = '00000000-0000-0000-0000-000000000000'::uuid
  OR EXISTS (
    SELECT 1 FROM deployments d
    WHERE d.id = @id AND d.owner_id = @owner_id AND d.status = 'running'
  )
)::boolean;

-- name: LockAppForDeploy :one
-- Serialises the deploys of one app, and nothing else.
--
-- beginDeployment retires the previous deployment and then opens a new one.
-- Two of those interleaving — two clicks, or a webhook arriving on top of a
-- redeploy — each retire nothing, because neither has created its row yet, and
-- then each create one. The app ends up with two deployments that both believe
-- they are current, which is the same failure by a different route.
--
-- Taking the app's own row first makes the pair atomic. It blocks only another
-- deploy of the same app.
SELECT id FROM apps WHERE owner_id = @owner_id AND id = @id FOR UPDATE;

-- name: SetAppRunAsUser :exec
-- The user the app's image runs as, found by the build that made the image or
-- remembered on the deployment being gone back to. Guarded like SetBuiltImage,
-- because the two describe one image: a build that finishes after a rollback
-- would otherwise leave the older image running as the newer one's user.
UPDATE apps SET run_as_user = @run_as_user, updated_at = now()
WHERE apps.owner_id = @owner_id AND apps.id = @id
  AND (
    @deployment_id::uuid = '00000000-0000-0000-0000-000000000000'::uuid
    OR EXISTS (
      SELECT 1 FROM deployments d
      WHERE d.id = @deployment_id AND d.owner_id = apps.owner_id
        AND d.app_id = apps.id AND d.status = 'running'
    )
  );

-- name: SetAppReleaseCommand :one
UPDATE apps
SET release_command = @release_command,
    updated_at      = now()
WHERE owner_id = @owner_id AND id = @id
RETURNING *;

-- Written whether the release passed or failed.
--
-- A failed release's reason is in its log, and dropping the log on failure is
-- how a vetoed deploy becomes impossible to explain — which is the one case
-- somebody actually needs it.
-- name: SetDeploymentRelease :exec
UPDATE deployments
SET release_status = @release_status,
    release_log    = @release_log
WHERE owner_id = @owner_id AND id = @id;

-- Switching on forgets the last head seen and the last commit tried. They may be
-- weeks old, and the next poll would deploy whatever has been pushed since, or
-- retry something nobody is waiting for.
-- name: SetAppAutoDeploy :one
UPDATE apps
SET auto_deploy = @auto_deploy,
    polled_sha  = CASE WHEN auto_deploy THEN polled_sha ELSE '' END,
    attempted_sha = CASE WHEN auto_deploy THEN attempted_sha ELSE '' END,
    attempt_count = CASE WHEN auto_deploy THEN attempt_count ELSE 0 END,
    updated_at  = now()
WHERE owner_id = @owner_id AND id = @id
RETURNING *;

-- name: SetAppWebhookSecret :exec
UPDATE apps SET webhook_secret = @webhook_secret, updated_at = now()
WHERE owner_id = @owner_id AND id = @id;

-- name: SetAppDeployKey :exec
UPDATE apps
SET deploy_key = @deploy_key, deploy_key_public = @deploy_key_public, updated_at = now()
WHERE owner_id = @owner_id AND id = @id;

-- Takes the right to deploy one commit, or returns no row.
--
-- One statement, because GitHub can deliver a push twice at the same moment and
-- every replica polls. The second to arrive waits for the first one's row, then
-- finds the commit already claimed.
--
-- Refused when the commit is live, or went live inside a newer one (a count of
-- 0). Refused while a deploy of the app is running, and in the moments between a
-- claim and the row that says so; a minute is far longer than that takes, and
-- short enough to get past if the process died in between.
--
-- Everything else is allowed to a webhook, since a person redelivering one is
-- asking for another try. A poll asks every few minutes whatever happens, so it
-- also waits after each failure and gives up after max_attempts. The wait is
-- counted from the failure and not from the start of the try: a build can take
-- longer than the wait does.
-- name: ClaimDeployAttempt :one
UPDATE apps
SET attempt_count = CASE WHEN attempted_sha = @sha THEN attempt_count + 1 ELSE 1 END,
    attempted_sha = @sha,
    attempted_at  = now(),
    updated_at    = now()
WHERE apps.owner_id = @owner_id AND apps.id = @id
  AND apps.last_deployed_sha <> @sha
  AND (
    apps.attempted_sha <> @sha
    OR (
      apps.attempt_count > 0
      AND NOT EXISTS (
        SELECT 1 FROM deployments d
        WHERE d.owner_id = apps.owner_id AND d.app_id = apps.id AND d.status = 'running'
      )
      AND (
        apps.attempted_at < now() - interval '1 minute'
        OR EXISTS (
          SELECT 1 FROM deployments d
          WHERE d.owner_id = apps.owner_id AND d.app_id = apps.id
            AND d.started_at >= apps.attempted_at
        )
      )
      AND (
        NOT @polling::boolean
        OR (
          apps.attempt_count < @max_attempts::integer
          AND GREATEST(apps.attempted_at, (
            SELECT max(d.finished_at) FROM deployments d
            WHERE d.owner_id = apps.owner_id AND d.app_id = apps.id
          )) < now() - make_interval(mins =>
            CASE WHEN apps.attempt_count = 1 THEN @first_wait_minutes::integer
                 ELSE @later_wait_minutes::integer END)
        )
      )
    )
  )
RETURNING *;

-- Lets the next try through at once, when one was claimed and never started.
-- name: ReleaseDeployAttempt :exec
UPDATE apps SET attempted_at = now() - interval '1 day'
WHERE owner_id = @owner_id AND id = @id AND attempted_sha = @sha;

-- Stops a poll from trying a commit again, because somebody has just rolled back
-- and the retry would undo that. One count past the limit, which is where
-- StopDeployAttempts leaves it: a webhook redelivered on purpose still gets
-- through, and so does the next commit.
-- name: HoldDeployAttempts :exec
UPDATE apps SET attempt_count = 1 + @max_attempts::integer
WHERE owner_id = @owner_id AND id = @id AND attempt_count > 0;

-- Marks that polling has given up on a commit. One caller succeeds, once, so it
-- is said once and not every five minutes for as long as the commit is there.
-- name: StopDeployAttempts :execrows
UPDATE apps SET attempt_count = attempt_count + 1
WHERE apps.owner_id = @owner_id AND apps.id = @id AND apps.attempted_sha = @sha
  AND apps.attempt_count = @max_attempts::integer
  AND NOT EXISTS (
    SELECT 1 FROM deployments d
    WHERE d.owner_id = apps.owner_id AND d.app_id = apps.id AND d.status = 'running'
  );

-- Records the commit a deployment put live, from what its build reported and not
-- from what a push announced: the build takes the head of the branch, which may
-- have moved on.
--
-- Written only while that deployment is current, for the reason SetBuiltImage
-- gives. The attempt is settled either way. If a different commit was attempted,
-- a newer one went out in its place, and a redelivery of it must not build again.
-- name: SetAppDeployedSHA :exec
UPDATE apps
SET last_deployed_sha = b.commit_sha,
    attempted_sha     = CASE WHEN apps.attempted_sha = b.commit_sha THEN '' ELSE apps.attempted_sha END,
    attempt_count     = 0,
    updated_at        = now()
FROM deployments d
JOIN builds b ON b.deployment_id = d.id AND b.owner_id = d.owner_id
WHERE apps.owner_id = @owner_id AND apps.id = @id
  AND d.id = @deployment_id AND d.owner_id = apps.owner_id AND d.app_id = apps.id
  AND d.status = 'running'
  AND b.status = 'succeeded' AND b.commit_sha <> '';

-- A webhook saw this commit on the app's branch, whether or not it deployed it.
-- name: RecordSeenSHA :exec
UPDATE apps SET polled_sha = @polled_sha
WHERE owner_id = @owner_id AND id = @id;

-- A poll saw this commit. Succeeds for one caller only: every replica polls, and
-- they all find the same new head.
-- name: ClaimSeenSHA :execrows
UPDATE apps SET polled_sha = @polled_sha
WHERE owner_id = @owner_id AND id = @id AND polled_sha = @previous_sha;

-- Candidates a push might affect.
--
-- Deliberately NOT filtered by repository URL in SQL. The URL in a webhook
-- payload is attacker-controlled — anybody can POST a body naming any
-- repository — so it must never be the thing that selects which app is
-- deployed. The signature does that: every candidate is tried and only the one
-- whose secret verifies is acted on, which is why this returns them all.
-- name: ListAutoDeployApps :many
SELECT * FROM apps WHERE auto_deploy AND webhook_secret IS NOT NULL;

-- name: ListAutoDeployAppsForOwner :many
SELECT * FROM apps WHERE owner_id = @owner_id AND auto_deploy;

-- Every repository on the install, for the same check.
-- name: ListRepoURLs :many
SELECT DISTINCT repo_url FROM apps WHERE repo_url <> '' ORDER BY repo_url;
