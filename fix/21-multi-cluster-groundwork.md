# 21 Multi-cluster: groundwork

| | |
|---|---|
| Branch | `feat/clusters-groundwork` |
| Needs | 01, and read 20 |
| Main files | new `internal/placement`, `internal/app/*.go`, `internal/web/*.go`, `cmd/ozymandis/main.go`, a migration |

## Goal

Every call to a cluster goes through a lookup by cluster id. There is still one cluster,
and nothing visible changes.

## Confirm first

Count the places that use `s.orch`. At `4b3af12` there were 21 in `internal/app` and 16
in `internal/web`:

```sh
grep -rnE 's\.orch\.' --include='*.go' internal/app internal/web | grep -v _test
```

Put the list in the pull request, with what each became.

## Step 1: schema

New table `clusters`:

| Column | Notes |
|---|---|
| `id uuid` | primary key |
| `slug text` | unique, same rule as project slugs |
| `name text` | |
| `is_primary boolean` | a partial unique index allows only one |
| `kubeconfig_sealed bytea` | null for the primary |
| `app_domain`, `cname_target`, `cert_resolver`, `ingress_namespace` | text, default empty |
| `created_at`, `updated_at`, `created_by` | |

A check constraint: the primary has no kubeconfig and every other cluster has one.

There is no `owner_id`. Add the table to `exempt` in `internal/store/store_test.go` with
the reason.

In the same migration:

- Insert the primary with slug `primary` and a fixed id, so that code and tests can refer
  to it.
- Add `apps.cluster_id` and `projects.cluster_id`, `NOT NULL`, defaulting to the
  primary's id, with foreign keys that **restrict** deletion.

The default is what lets the previous binary keep inserting rows after a rollback. Keep it.

In this file the primary's settings still come from the environment. Leave its four
settings columns empty.

## Step 2: the lookup

New package `internal/placement`:

```go
// Clusters resolves the cluster an app runs in.
type Clusters interface {
	For(ctx context.Context, id uuid.UUID) (orchestrator.Orchestrator, error)
	Primary() orchestrator.Orchestrator
	List(ctx context.Context) ([]Info, error)
}
```

- `placement.Single(orch)` serves the primary only. The engine uses it for now, and so do
  the tests.
- An unknown id returns an error, never the primary. Falling back would apply or delete
  something in the wrong cluster.

## Step 3: the app service

- `NewService` takes `placement.Clusters` in place of the orchestrator.
- Add `ClusterID` to `App`, filled in by `toApp`.
- Add one helper, `s.cluster(ctx, a)`, and use it at every call.
- Do the type assertions on what it returns: `Runner`, `Executor`, `HTTPLogger`,
  `VolumeRemover`, `backup.Runner`.
- `Builder` and the poller's `RemoteReader` stay on the primary.
- Loops that cover all apps, such as the reconciler, must group by cluster and carry on
  when one does not answer.
- `web.Options` takes the lookup too. Pages about the whole cluster use the primary until
  file 24.

## Step 4: a slow cluster must not slow the rest

`List` asks for each app's status in turn, and the client has no time limit.

- Give each status read its own limit of 2 seconds.
- Read them at the same time, at most 8 at once.
- If a cluster's first read in a request times out, mark its other apps unknown without
  asking again.
- Apply the same to `ListInProject` and to the pod, event and volume reads on the overview.

Do not set `Timeout` on the REST configuration. It would also cut off log streams, `exec`
and long waits. Use a context for each call.

`StatusKnown` already separates "did not answer" from "not running". Keep that.

## Step 5: health

`/healthz` depends on the primary and the database only. Say so in its comment, with the
reason: `upgrade.sh` restores the old binary when this fails.

## Step 6: documents

Change the seam tables in `README.md` and `ARCHITECTURE.md`. State which package a
wrapping application replaces.

## Tests

- All existing tests pass using `placement.Single`, with no change to what they assert.
- Two recording orchestrators, one app in each: every operation reaches its own and never
  the other. Cover create, deploy, scale, delete, logs, exec, release, backup and volume
  removal. **The main one.**
- An app whose cluster id is unknown: delete fails, and neither orchestrator is called.
- One cluster that never answers and 20 apps in another: `List` returns within 3 seconds
  and the healthy apps have a status.
- A remote that is down leaves `/healthz` at 200.
- The migration, run on a database that has apps, puts them all in the primary. The
  previous version's insert still works afterwards.

**Tempting wrong version:** returning the primary when an id is not found, "to be safe".

## Done when

- [ ] No `s.orch` remains in `internal/app` or `internal/web`
- [ ] An existing install upgrades with no pod restarted, checked on a real cluster
- [ ] Downgrading to the previous binary still works
- [ ] The dashboard looks exactly the same
