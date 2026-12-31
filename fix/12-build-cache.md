# 12 Build cache

| | |
|---|---|
| Branch | `feat/build-cache` |
| Needs | 13 is advised |
| Main files | `internal/orchestrator/k8s/buildjob.go`, `internal/orchestrator/k8s/build.go` |

## Problem

The workspace is an `emptyDir`, so BuildKit's layers and the buildpack cache are
thrown away after every build. Changing one line downloads and compiles every
dependency again.

The workspace also has no size limit, so one build can fill the node's disk, which is
shared with the apps and with Postgres.

## Confirm first

- `dockerfileStep` passes neither `--import-cache` nor `--export-cache`.
- `buildpackStep` puts `-cache-dir` in the workspace.
- No `EmptyDir` in `buildJob` has a `SizeLimit`.

## Design

One persistent volume for each app in the build namespace, mounted into the Dockerfile
and buildpack steps only.

- **Not a registry cache.** Exporting one needs the push credential inside the step
  that runs repository code. This codebase deliberately keeps it out.
- **One per app, never shared.** Repository code can write to the cache. If two apps
  shared one, either could alter what the other builds. Derive the volume's name from
  the owner and the app, as `Namespace` does.
- **The cache must never break a build.** If the volume is missing, full or damaged,
  build without it.

## Steps

1. Add the owner and app identity needed to name the volume to `BuildRequest`, if it is
   not already enough.
2. In `Build`, make sure the claim exists: `ReadWriteOnce`, 5Gi, labelled with owner
   and app. If creating it fails, log and continue without a cache.
3. Mount it at `/cache` in the two build steps. Not in clone, fence or push.
4. Dockerfile step: pass
   `--import-cache type=local,src=/cache/buildkit` when it exists, and
   `--export-cache type=local,dest=/cache/buildkit-new,mode=max`. After a successful
   build, swap the new directory in and delete the old one. The local exporter never
   removes old entries, so writing to a new directory is what limits growth.
5. Buildpack step: use `-cache-dir=/cache/cnb`.
6. Permissions: the steps run as 1000 and 1001 and share group 1000. The pod's
   `fsGroup` covers the volume; check it on a real cluster.
7. If a build fails **because of** the cache, clear it and try once without. Detect it
   from an explicit marker the script prints, not by guessing from the log. A failure
   in the user's code must not be retried.
8. Delete the claim when the app is deleted.
9. Add a "Clear build cache" action for admins, in the dashboard and the API. Someone
   will need it.
10. Give the workspace `emptyDir` a `SizeLimit` of 10Gi. Make the message for an
    evicted build say that it ran out of space.
11. On a cluster with several nodes, a `local-path` volume ties an app's builds to one
    node. Note this in the comment. If that node is gone the claim can never bind, so
    build without the cache after a short wait.

## Tests

- The registry credential is still mounted only in the push step.
- The cache volume is mounted in exactly two steps.
- Two apps with the same name under different owners get different volumes.
- Failing to create the claim still produces a Job.
- Deleting the app deletes the claim.

**Tempting wrong version:** one cache volume for the whole install. It is faster and it
lets one app influence another's build. The third test must catch it.

## Check on a real cluster

Build a small Node app and a small Go app, once with a Dockerfile and once without.
Change one source line and build again. Record all the times in the pull request. If the
second build is not clearly faster, say so and do not merge.

## Done when

- [ ] A second build of an unchanged dependency list does not download it again
- [ ] Damaging the cache by hand still gives a successful build
- [ ] A build that writes 20Gi fails alone and the node stays healthy
