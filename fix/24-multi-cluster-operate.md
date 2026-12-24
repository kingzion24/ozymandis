# 24 Multi-cluster: operate every cluster

| | |
|---|---|
| Branch | `feat/clusters-operate` |
| Needs | 23 and 06 |
| Main files | `internal/web/server.go`, `internal/web/node_join.go`, `internal/web/node_remove.go`, `internal/cluster`, `internal/app/reconcile.go` |

## Goal

The cluster pages, node actions and alerts work for each cluster, not only the primary.

## Step 1: cluster pages

- `/cluster`, `/cluster/nodes`, `/pods`, `/volumes` and `/events` take a `cluster`
  parameter holding a slug. No parameter means the primary, so old links work.
- An unknown slug is a 404. It never falls back to the primary.
- Show a selector when there is more than one, and keep the choice while moving between
  tabs.
- The overview shows each cluster's state on its own line. One that does not answer says
  so, with the time it last did, and does not hold up the rest.

## Step 2: node actions

- Cordon, drain and remove send the cluster's id with the form. The page and the action
  must agree on it.
- The confirmation names the node **and** the cluster. Node names are often the same in
  two clusters.
- Check `NodeManager` on that cluster. If the service account was not given node
  permissions (file 22), hide the actions and say how to allow them.

## Step 3: joining nodes

`cluster_join` holds one row by constraint.

- Migration: add `cluster_id`, backfilled with the primary's id, make it the primary key,
  and drop the old `id = 1` check.
- The previous binary writes `id = 1` with `ON CONFLICT`. Check that query. If the change
  would break it after a rollback, keep the old column and constraint for one release and
  remove them in the next.
- `Joiner`'s methods take a cluster.
- The generated command must be for the cluster shown on the page. A test should read the
  address out of the command.

Do the same for `platform_dns`, or move its values into `clusters` and leave the old table
unused for one release.

## Step 4: background work

- The reconciler and `CheckBackups` go through clusters independently, each with its own
  time limit. One that is down must not delay the others.
- Decide nothing about apps in a cluster that does not answer.
- `confirmRollout` currently marks a deployment failed at its deadline even if it never got
  an answer. When every read failed, say "the cluster did not answer" and do not imply that
  the app is at fault. This also improves a single-cluster install.

## Step 5: alerts

Add to the events from file 06:

- `cluster.unreachable`, after 5 minutes without an answer
- `cluster.recovered`
- `cluster.identity_changed`, when the stored uid no longer matches

Clusters belong to the install, so send these to the team named by `OZYMANDIS_OWNER_ID`.

While a cluster is unreachable, hold back `backup.overdue` for its apps. One message about
the cause is better than twenty about its effects.

## Tests

- Two clusters each with a node called `node-1`: draining one leaves the other alone.
  **The main one.**
- The join command contains the selected cluster's address and token.
- An unknown cluster slug on an action changes nothing.
- One cluster hanging: the reconciler still settles the other's builds within its normal
  interval.
- Unreachable for 4 minutes sends nothing; for 6, one message; after recovery, one more.
- The migration keeps the primary's join settings.

**Tempting wrong version:** keeping the selected cluster in the session. With two tabs open,
the action goes to whichever was opened last.

## Done when

- [ ] Every action on a cluster page affects the cluster named on that page
- [ ] Stopping a remote produces one alert and no slow pages
- [ ] A node can be joined to, drained in and removed from a remote cluster
