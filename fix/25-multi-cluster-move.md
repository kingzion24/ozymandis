# 25 Multi-cluster: move a project

| | |
|---|---|
| Branch | `feat/clusters-move` |
| Needs | 24 and 05 |
| Main files | new `internal/app/move.go`, a migration, `internal/web`, `cmd/oz` |

## Goal

Move a project and all its apps from one cluster to another, with a way back until the end.

This can lose data if done wrongly. Build it in two pull requests: projects without storage
first, then projects with storage.

## Design

A move is a recorded sequence of steps, not one function call. It takes minutes, the control
plane may restart, and a person has to change DNS in the middle.

New table `project_moves`: `id`, `owner_id`, `project_id`, `from_cluster`, `to_cluster`,
`state`, `message`, timestamps. A partial unique index allows one unfinished move for each
project.

| State | What happens | Way back |
|---|---|---|
| `checking` | Checks below | nothing to undo |
| `copying` | Apps are created in the new cluster at zero replicas | delete the copies |
| `transferring` | Storage only: stop the old apps, back up, restore in the new cluster | start the old apps |
| `starting` | Start the new apps and wait for them to be ready | stop the new, start the old |
| `switching` | New host names are live; the user changes DNS for custom domains | stop the new, start the old |
| `done` | The user confirms; the old copies are deleted | none |

`apps.cluster_id` and `projects.cluster_id` change once, in one transaction, when `starting`
succeeds. Until then every normal action still goes to the old cluster.

Each step can be repeated safely. After a restart, the reconciler reads the state and
continues, or stops with a message. **Nothing is deleted from the old cluster until a person
confirms.**

While a move is running, refuse deploys, scaling, setting changes and deletion for these
apps. The poller and webhooks must not start a deploy; the commit should be picked up
afterwards.

## Checks before starting

- Both clusters answer, and their stored uids match.
- The new cluster can pull the project's images.
- No variable refers to an app outside the project by its in-cluster address, and none
  outside refers in. List any that do.
- The new cluster has the app domain and certificate resolver the project needs.
- With storage: a backup destination that both clusters can reach, a default storage class
  in the new cluster, and enough space if that can be read.
- No deploy, backup or restore is running.

## Host names and certificates

- Platform host names change, because each cluster has its own app domain. Show the old and
  new names before starting.
- Custom domains stay, but their DNS must point at the new cluster. Show each record to
  change, and check with the existing resolver.
- The new cluster can only get a certificate once DNS points at it, so expect a short time
  without a valid one. Say this before starting.
- Keep the old apps running, when there is no storage, until DNS has changed. Visitors with
  old DNS answers are still served.
- With storage, never let both copies run. Both would accept writes, and one set would be
  lost.

## Moving data

Use the existing restic path: `BackupNow`, then a restore into the new cluster.

1. Scale the old apps that write to zero and wait until their pods are gone.
2. Keep the Postgres app running for the dump, with nothing connected to it.
3. Take a backup made for this move. Do not reuse last night's.
4. Record the exact snapshot id and restore that one, never `latest`.
5. Compare before going on: table count and row counts for Postgres, file count and total
   size for a volume.
6. Stop the old Postgres before starting the new apps.

If any step fails, start the old apps again and say so. Their volumes have not been touched.

Connection strings hold the in-cluster address. The namespace is a hash of the owner and app
name and does not change, so they stay correct. Confirm it with a test.

## Interface

- Project settings: "Move to another cluster". It shows the checks, the downtime to expect,
  and the host name changes, and asks for the project's name to confirm.
- A progress page that reads from the table, with "Go back" while that is possible.
- `oz project move`, with `--dry-run` to run only the checks.
- Admin role or above.

## Tests

- Stop the process at each state and start it again. The move continues or can be reversed,
  and an app never runs in two places when it has storage. **The main one.**
- A failure in each state, then going back, leaves the old apps serving and the new copies
  gone.
- A push during a move starts nothing, and deploys afterwards.
- A variable that refers across projects stops the move at the checks.
- A comparison that does not match stops the move before anything is switched.
- Old copies are never deleted without confirmation, whatever the state.

**Tempting wrong version:** updating `cluster_id` first and letting a normal deploy recreate
everything. The apps appear in the new cluster with empty volumes, and the old data is left
where nothing refers to it.

## Check on real clusters

With two k3d clusters, move a web app with Postgres holding 100,000 rows, and compare the
rows. Then do it again and cut the connection to the new cluster partway through each state.

## Done when

- [ ] A project without storage moves with no failed requests on a host name whose DNS is
      changed in advance of removing the old copy
- [ ] A project with a database moves with every row present and the downtime recorded
- [ ] Going back works from every state before `done`
- [ ] The guide explains downtime, DNS and certificates in plain words
