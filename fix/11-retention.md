# 11 Retention and cleanup

| | |
|---|---|
| Branch | `fix/retention` |
| Needs | 05 |
| Main files | new `internal/app/retention.go`, `internal/registry`, `internal/store/queries`, `cmd/ozymandis/main.go` |

## Problem

Three things grow without limit:

- **Build logs.** Each build's full log stays in `builds.log`.
- **Registry images.** Each deploy pushes a new tag. None is ever deleted.
- **Expired sessions and tokens.** `DeleteExpiredSessions` and
  `DeleteExpiredAPITokens` are defined and generated, but nothing calls them.

## Confirm first

Search for callers of both queries outside `internal/store/dbgen`, and for any code
that deletes an image from a registry. There should be none.

## Design

One loop, `RunRetention`, beside the reconciler: once at startup after a random delay
of a few minutes, then daily. Take a Postgres advisory lock (`pg_try_advisory_lock`)
so that only one replica does the work.

| What | Keep |
|---|---|
| Build logs | the last 10 builds of each app, and anything under 30 days old |
| Images | everything in use, and the last 10 applied deployments of each app |
| Sessions and tokens | delete once expired |
| `exec_sessions` | everything. It is a record of who opened a shell |
| Deployment rows | everything. They are small and form the history |

Clear a build's log text and keep its row, so the history still shows the commit and
the result.

## Part A: database

1. Add a query that sets `log = ''` and a new `log_pruned_at` on old finished builds,
   in batches of 500. Never touch a running build.
2. Show "This log was removed after 30 days" when `log_pruned_at` is set. An empty log
   otherwise looks like a build that printed nothing. Add it to the gallery.
3. Call the two existing expiry queries.

This is a complete change. Open it as its own pull request.

## Part B: registry

In its own branch, `feat/image-pruning`.

1. Add `Prune` to the registry package, using the standard registry HTTP API: read the
   tag's digest from the manifest, then `DELETE /v2/<name>/manifests/<digest>`.
2. Work out what to delete from the database, not from a registry listing. Candidates
   are images recorded on this install's own deployments. This cannot delete an image
   that something else pushed.
3. Build the keep list, by **digest** as well as by tag, because two tags may share
   one digest and deleting it removes both:
   - `apps.image` for every app
   - images of `active` and `running` deployments
   - the last 10 applied deployments of each app
4. Check the keep list again immediately before each delete. A rollback may have
   started since.
5. Record success as `deployments.image_pruned_at`, and make rollback refuse those
   rows with a clear message.
6. Handle registries that do not support deletion. A 405 or 404 on the delete method
   means "not supported": log it once and stop for that day. GitHub's registry needs
   its own packages API and a different token; leave it out and say so in the guide.
7. Follow the registry's authentication challenge. Some answer 401 and name a token
   service.
8. A self-hosted registry frees disk only when its own garbage collection runs.
   Document the command.
9. When an app is deleted, its images become candidates. The deployment rows go with
   the app, so record the images first in a small `pending_image_deletions` table.

Start with a setting, `OZYMANDIS_PRUNE_IMAGES`, off by default. When it is off, log
what would be deleted.

## Tests

- A build log 31 days old and outside the last 10 is cleared; either condition alone
  keeps it.
- An expired session is deleted and a live one is not.
- Two services running at once: one does the work.
- Images in use, or among the last 10 applied, are never deleted.
- Two tags with one digest, one of them in use: nothing is deleted. **The main one.**
- A rollback that begins during a prune keeps its image.
- A registry that answers 405 gives one log line and no error.

**Tempting wrong version:** listing every tag in the registry and deleting those the
database does not know. On a shared registry account that deletes other people's
images.

## Done when

- [ ] Against a local `registry:2`, old images go and every listed rollback works
- [ ] Database size is stable over repeated builds in a test
- [ ] The guide explains what is kept and how to turn image cleanup on
