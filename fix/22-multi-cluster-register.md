# 22 Multi-cluster: register a cluster

| | |
|---|---|
| Branch | `feat/clusters-register` |
| Needs | 21 |
| Main files | `internal/placement`, `internal/orchestrator/k8s/client.go`, new `internal/orchestrator/k8s/kubeconfig.go`, `internal/web`, new `build/cluster/agent.yaml` |

## Goal

The superuser can add, check and remove a second cluster. Nothing can be deployed to it
yet.

## Step 1: read a kubeconfig safely

A kubeconfig is not only data. It can name a program for the client to run, and files for
it to read. Both would happen on the control plane's server.

Add a function that takes the pasted text and returns a clean connection:

1. Parse with `clientcmd.Load`. Never write the text to disk and never use the default
   loading rules.
2. Take the current context only. If there is none and there are several, ask the user to
   choose one.
3. **Refuse**, with a message naming the field, if any of these is set:
   - `exec` or `auth-provider`
   - `certificate-authority`, `client-certificate`, `client-key` or `tokenFile`, which are
     file paths; the `-data` versions are fine
   - `insecure-skip-tls-verify`
   - `proxy-url`
   - impersonation fields
4. Require `https`. Refuse loopback, link-local and unspecified addresses, checking again
   when connecting. Private and overlay addresses are expected and allowed.
5. Require a token, or a client certificate with its key.
6. Build a **new** `rest.Config` by copying only: address, CA data, server name, token,
   certificate data and key data. Do not pass the parsed object along. A field added to
   the format later is then left out by default.

Seal that reduced form, not the original text.

## Step 2: limited access

Add `build/cluster/agent.yaml`: a namespace, a service account, a ClusterRole, a binding
and a token Secret. The user applies it to the new cluster.

- Build the rule list from what `internal/orchestrator/k8s` really calls. Go through every
  client call and list the resource and verb. Do not use `*` and do not bind
  `cluster-admin`.
- Leave out node changes by default. Offer them in a second file, `agent-nodes.yaml`, so
  that `NodeManager` works only where somebody chose to allow it.
- Creating pods anywhere is already very powerful. Say so in the file's comment instead of
  implying that the role is harmless.
- Add a short script to print the kubeconfig to paste.

## Step 3: checks

Run these before saving, and again from a "Check" button. Show each result with its fix:

1. The address answers and the certificate is valid.
2. The Kubernetes version is supported.
3. Every permission needed is granted, using `SelfSubjectAccessReview`. List the missing
   ones.
4. A default storage class exists. Warning only.
5. An ingress class exists. Warning only.
6. The cluster is not already registered. Compare the uid of the `kube-system` namespace
   with the primary's and each remote's. Two entries for one cluster would let deleting an
   app in one remove it from the other.

Saving needs 1, 2, 3 and 6. Store the uid. If it changes later, refuse to use the cluster:
the address now leads somewhere else.

## Step 4: connections

Replace `placement.Single` with an implementation backed by the database:

- Create clients when first needed, and keep them by id and `updated_at`.
- Changing or removing a cluster drops its client at once.
- A failure to unseal or connect returns `orchestrator.NewUnavailable(err)`, so its apps
  show as unknown and everything else works.
- The primary keeps working even if the `clusters` table cannot be read.

## Step 5: interface

- Dashboard: Settings › Clusters, superuser only, mounted only when a secret key exists.
  List with state, add, check, rename, replace credentials, remove. Add the states to the
  gallery.
- API: `GET /api/v1/clusters` for members, giving slug, name and state only. Never return
  the address or credential.
- CLI: `oz clusters`.
- Removing a cluster is refused while a project or app uses it, and the message names them.
  The primary cannot be removed.
- Removing it deletes nothing in the cluster. Say so.
- Log who added or removed a cluster. Never log the credential.

## Tests

- One test for each refused field in step 1, including several at once.
- A kubeconfig whose `exec` would create a file: it is refused and no file appears.
  **The main one.**
- Unknown fields do not reach the `rest.Config`.
- A name that resolves to loopback at connection time is refused.
- Registering the primary again is refused by uid.
- Replaced credentials are used on the next call.
- A member and a team owner both get 403 on every change.
- The API and the pages never contain the token. Search the output for it.

**Tempting wrong version:** saving the text to a temporary file and calling the existing
`restConfig`. It accepts every field above.

## Check on real clusters

Two k3d clusters. Register the second using `agent.yaml`. Remove one permission and check
that the page names it. Stop the second cluster and check that the first is unaffected.

## Done when

- [ ] A second cluster can be added using only the documented steps
- [ ] The service account can do what Ozymandis needs, and is refused something it does not
- [ ] Nothing about the primary changed

## Owner's step

Apply `agent.yaml` to the new cluster and paste the result. Connect over a private network
where possible, so the Kubernetes API is not open to the internet.
