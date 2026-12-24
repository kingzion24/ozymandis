# 05 Rollback

| | |
|---|---|
| Branch | `feat/rollback` |
| Needs | 02 |
| Main files | `internal/app/service.go`, `internal/store/queries/apps.sql`, `internal/api/server.go`, `internal/web/server.go`, `internal/web/pages.templ`, `cmd/oz` |

## Problem

Every build pushes its own image tag so that an older one can be put back, and
comments in the code speak of a rollback menu. No rollback exists. Redeploying an
app built from Git always rebuilds the head of the branch, so when a bad version is
live the only way back is to push a revert and wait for a build.

## Confirm first

- Search for a rollback route, service method or `oz` command. There should be
  none.
- Read the comments on `SetDeploymentImage`, `SetBuiltImage` and `revisionFor`.

## Design

A rollback is a new deployment that applies an image which was live before. It
builds nothing.

**Which deployments qualify.** Status is not enough. A deployment replaced while it
was still building is `superseded` and carries the image it was going to replace.
Record the fact directly: `deployments.applied_at`, set when `apply` succeeds.

**The user the image runs as.** `apps.run_as_user` describes the newest build. An
older image may need another. Store it on the deployment too.

**What is not rolled back.** Variables, secrets, volumes and the database stay as
they are now. Say this in the dashboard and in the command's output.

**Release command.** Skip it. It usually runs migrations forward, and the older
image's migrations are older. Record it as `skipped` with the reason in the log.

**Automatic deploys.** Do not touch `last_deployed_sha`. The poller compares it with
the head of the branch; if a rollback changed it, the next pass would redeploy the
bad commit five minutes later. The next new push deploys as normal.

## Steps

1. Migration on `deployments`: add `applied_at timestamptz` and
   `run_as_user bigint NOT NULL DEFAULT 0`. Backfill `applied_at` from
   `COALESCE(finished_at, started_at)` for:
   - rows with status `active`
   - `superseded` rows whose build succeeded and whose `builds.image` equals the
     deployment's image
   - `superseded` rows of apps whose source is not `git`
2. Set `applied_at` and `run_as_user` right after `apply` succeeds, on every path:
   `Create` for an image app, `Scale`, `Redeploy` and `deployInBackground`.
3. Add `Service.Rollback(ctx, ownerID, name string, target uuid.UUID) (Deployment, error)`:
   - Load the app and the deployment. Return `ErrNotFound` if the deployment
     belongs to another app or owner.
   - With no target, choose the most recent applied deployment whose image differs
     from the current one.
   - Refuse, with a clear message, if it was never applied, if the image is
     `PendingImage`, or if it is already the current image.
   - Call `beginDeployment` with revision `rollback:<first 8 of the target id>`.
     This also stops an unfinished build from being applied afterwards.
   - Write `apps.image` using `SetBuiltImage`, whose guard already fits, and the
     stored user.
   - Record the release as skipped, `apply`, then `finishDeployment`.
4. API: `POST /api/v1/apps/{name}/rollback` with an optional `deployment_id`. Same
   role as `deploy`. Add `can_rollback` to the deployment JSON.
5. CLI: `oz rollback --app web [deployment-id]` with `--watch`, sharing
   `watchDeployment`. Show in `oz releases` which rows can be rolled back to.
6. Dashboard: a "Roll back to this" button on qualifying rows of the deployment
   list, with a confirmation naming the image and what is not rolled back. Same
   role as Redeploy. Add the state to the gallery.
7. Add the method to the `Apps` interfaces in `internal/api` and `internal/web`,
   and to their test fakes.
8. Document it in `USER_GUIDE.md` and add it to the API table in
   `ARCHITECTURE.md`.

## Tests

- After deploys A and B, a rollback applies A's image and calls no builder.
- A deployment replaced during its build is refused. **This is the main one.**
- Another team's deployment id gives "not found".
- A rollback while a build is running: the build's image is never applied.
- After a rollback, a poll that reports the same head starts nothing.
- An older image with a different user runs as that user.
- The release command does not run.
- Rolling back twice returns to the version before.

**Tempting wrong version:** offering every deployment that is not `failed`. The
second test must catch it.

## Done when

- [ ] On a real cluster, a bad deploy is reversed from the CLI in the time a pod
      takes to start
- [ ] The dashboard offers only images that were really live
- [ ] If the registry no longer has the image, the deployment fails with that
      reason
