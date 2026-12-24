# 23 Multi-cluster: deploy to a cluster

| | |
|---|---|
| Branch | `feat/clusters-deploy` |
| Needs | 22 |
| Main files | `internal/app/project.go`, `internal/app/service.go`, `internal/app/networking.go`, `internal/app/variable.go`, `internal/app/template.go`, `internal/domain`, `internal/web`, `internal/api` |

## Goal

A project can be created in any registered cluster, and its apps deploy, build and get host
names there.

## Step 1: choose the cluster

- `CreateProject` takes a cluster and defaults to the primary. Offer the choice only when
  there is more than one.
- An app takes its project's cluster when it is created. Read it inside the same
  transaction, and lock the project row so that it cannot change in between.
- Once a project has apps, its cluster is fixed. Changing it is file 25.
- `MoveApp` to a project in another cluster is refused with a message saying why.
- `ProjectForRepo` and `DefaultProject` use the primary. The same repository may also have
  a project in another cluster, so look projects up by repository **and** cluster.
- `projects_owner_repo_idx` allows one project per repository in a team. Replace it with
  one on owner, cluster and repository, and add the cluster to `GetProjectByRepo`. After a
  rollback, the previous binary reads by owner and repository only and may pick either
  project. Order that query's new version so the primary comes first, and note the limit in
  the pull request.
- `POST /api/v1/apps` accepts an optional `cluster` or project. If both are given and
  disagree, refuse.
- Templates pass the project's cluster to each app they create.

App names stay unique within a team across all clusters. That is how the API and `oz` find
an app, and it keeps every existing command working.

## Step 2: settings per cluster

Move these from the install to the cluster: `AppDomain`, `CertResolver`, the CNAME target
and the ingress namespace.

- Add one method that returns a cluster's effective settings. For the primary, read the
  environment and `platform_dns` as today, so that nothing changes.
- Use it in `managedInput`, `hostSpecs`, `apply`, `Networking`, `AddDomain` and wherever
  else `opts.AppDomain`, `opts.CertResolver` or `cnameTarget` is read. Search for each and
  leave none behind.
- Each cluster needs its own app domain, for example `apps.example.com` and
  `staging.example.com`. Refuse one that equals, contains or is inside another cluster's:
  one DNS wildcard cannot point at two clusters.
- Every cluster's app domain is reserved against custom domains, not only the app's own.
- The network policy takes the ingress namespace of its own cluster.
- Validate these settings with the rules already in `internal/config`.

## Step 3: images

- Builds stay on the primary and push to the shared registry.
- `pullAuth` already carries the credential with each app. Check it reaches the remote
  namespace.
- Refuse to create an app built from Git in a remote cluster when the registry is plain
  HTTP or its host is a cluster-internal name. Say why.
- When a remote cannot pull, the rollout message should name the registry and the cluster.

## Step 4: links between apps

`recordLinks` finds another app's in-cluster address inside a variable. When that app is in
a different cluster, the address cannot work.

- Refuse to save such a variable, and explain. This applies to single values and to bulk
  import, which should name the variable and must not save half of the list.
- Do not list apps from other clusters where the dashboard offers a connection.

## Step 5: show it

Show the cluster's name on the app page, project page, app list and deployment list, and in
`oz apps`, `oz status` and the output of `oz deploy`. Hide all of it when there is one
cluster.

Before a destructive action on an app in a remote, name the cluster in the confirmation.

## Tests

- An app in a remote project is applied to that cluster and gets that cluster's app domain
  and certificate resolver.
- The project's cluster cannot change between reading it and creating the app. Use two
  transactions.
- A Postgres app and a web app from one template land in the same cluster.
- A variable that points across clusters is refused, and the import saves nothing.
- Overlapping app domains are refused in both directions.
- An app named `x` in cluster A cannot claim `x.<cluster B's domain>` as a custom domain.
- With one cluster, the rendered pages match the previous version. Compare the gallery.

**Tempting wrong version:** changing `apply` to use the cluster's settings and missing
`AddDomain` or `Networking`. The app works, and its domain page shows the wrong DNS target.

## Check on real clusters

With two k3d clusters and a shared registry: deploy an image app, a Git app, and a web app
with Postgres to the second. Reach each through that cluster's ingress. Run `oz logs`,
`oz exec`, a release command and a backup on each.

## Done when

- [ ] Every feature an app has on the primary works on a remote, checked one by one, with
      the list in the pull request
- [ ] No setting that describes a cluster is still read from the install's options
- [ ] An install with one cluster sees no difference
