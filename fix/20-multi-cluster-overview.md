# 20 Multi-cluster: overview and decisions

Read this before files 21 to 25. It contains no work of its own.

## What it is for

One control plane managing apps on several separate Kubernetes clusters, for example
staging and production, or two locations.

It is not for adding capacity. "Add a node" already joins another machine to the same
cluster.

## Words

- **Primary:** the cluster the install already uses. Its connection comes from
  `OZYMANDIS_KUBECONFIG`, as today. It cannot be removed.
- **Remote:** any other cluster. Its connection is sealed in the database.

## Decisions

These are settled. If one proves unworkable, stop and say why.

1. **An app is in exactly one cluster.**
2. **A project is in exactly one cluster, and its apps with it.** Connection strings use
   `<app>.<namespace>.svc.cluster.local`, which works only inside one cluster. Apps that
   talk to each other must be together.
3. **The app service looks up a cluster for each app.** It does not hold one
   orchestrator that hides several. Abilities are found by type assertion, and a wrapper
   would have to claim them all, so an install would offer things a cluster cannot do.
4. **Builds run on the primary.** Other clusters pull the finished image.
5. **The registry must be reachable from every cluster.** A plain-HTTP registry is
   refused for remotes, because each node there would need its own configuration.
6. **Clusters belong to the install, not to a team.** Only the superuser adds or removes
   them, for the reason given in migration `00012_cluster_join.sql`.
7. **Settings that describe a cluster are stored per cluster:** app domain, CNAME target,
   certificate resolver, ingress namespace, node join address and token.
8. **One control plane.** If it is down, apps everywhere keep serving and cannot be
   changed.

## Not included

- Running one app in several clusters at once
- Moving apps automatically when a cluster fails
- Sending visitors to the nearest cluster
- Creating clusters
- Networking between clusters

The first three need replicated data and traffic control between clusters. Do not add
partial support or settings for them.

## What goes wrong if it is done carelessly

| Risk | Where it is handled |
|---|---|
| One dead cluster makes every page slow | 21 |
| A remote outage makes `/healthz` fail, so `upgrade.sh` rolls back a good release | 21 |
| A kubeconfig runs a program on the control plane's server | 22 |
| A remote credential can do far more than Ozymandis needs | 22 |
| A host name points at a cluster the app is not in | 23 |
| Two apps are linked across clusters and cannot connect | 23 |
| An app is deleted from the wrong cluster | 21 and 25 |

## The seam in the documents

`README.md` and `ARCHITECTURE.md` say that a wrapping application supplies multi-cluster
placement. This work moves it into the engine. File 21 updates both, and keeps the
interface replaceable so that a wrapper can still supply its own.

## Order

21, 22, 23, 24, 25. Release and use each before starting the next. After 21 nothing
visible has changed, and that is how to tell it was done correctly.
