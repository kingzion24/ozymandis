# 01 The poller never runs

| | |
|---|---|
| Branch | `fix/poller` |
| Needs | nothing |
| Main files | `internal/app/poll.go`, `internal/orchestrator/k8s/task.go`, `internal/orchestrator/k8s/build.go`, `internal/orchestrator/k8s/buildjob.go` |

## Problem

Polling is the fallback for installs GitHub cannot reach. It has four faults, and
the first probably stops it working anywhere.

1. **The container is refused.** `lsRemote` sets no `RunAsUser`. `taskPodSpec`
   always sets `runAsNonRoot: true`. The poll image, `alpine/git:2.47.2`, runs as
   root by default. Kubernetes refuses to start a root image under that setting,
   so the Job waits until it times out.
2. **It starts one Job per app.** `pollOnce` groups apps by namespace on the
   assumption that a team shares one. `Namespace(ownerID, name)` hashes the owner
   and the app name, so every app has its own. `ARCHITECTURE.md` promises one Job
   per pass.
3. **One slow Job uses up everyone's time.** The Jobs run in turn under a single
   2-minute limit. The first stuck one consumes it and the rest are never checked.
4. **Private repositories cannot be read.** The deploy key is never passed, and
   the script sends git's errors to `/dev/null`, so nothing says so.

Fixing those four switches on a fifth, which is harmless only because the poller
does not run today:

5. **It deploys what the webhook declined.** `main.go` starts the poller on every
   install, with or without working webhooks. A pass deploys any app whose branch
   head differs from `last_deployed_sha`. When `ShouldDeploy` declines a push that
   touched nothing in the app's subdirectory, it records nothing, so the next pass
   would deploy it. The first pass would also rebuild every auto-deploy app whose
   stored commit is empty or old.

`poll_test.go` only covers `parseLsRemote` and `envKey`.

## Confirm first

- Read `taskPodSpec` in `k8s/task.go` and `lsRemote` in `app/poll.go`. Check that
  nothing sets a user for this task.
- On a local cluster, run a pod with that image, `runAsNonRoot: true` and no
  `runAsUser`. Expect `CreateContainerConfigError`.
- Print `Namespace("o", "a")` and `Namespace("o", "b")` and see they differ.

## Design

Read every repository in one Job, in the build namespace, using the machinery the
clone step already has: the build service account, the network fence, uid 1000,
the `passwd` line and a mounted key with mode `0400`. That keeps one way to
authenticate to a git host.

Only `git` runs in this Job and no repository code does, so one pod may hold
several deploy keys. Say that in the comment.

Add an optional interface beside `Builder` in `internal/orchestrator`:

```go
// RemoteReader reports the commit at the head of each repository.
type RemoteReader interface {
	RemoteHeads(ctx context.Context, reqs []RemoteRequest) (map[string]RemoteHead, error)
}

type RemoteRequest struct {
	Key     string // caller's id for the entry; use the app id
	RepoURL string
	Ref     string
	SSHKey  []byte // empty for a public repository
}

type RemoteHead struct {
	SHA string
	Err string // why it could not be read; empty on success
}
```

Key results by app id. Two teams may both have an app called `api`.

**Deploy a head that is new, not a head that is different.** Add
`apps.polled_sha`: the branch head most recently seen, by a poll or a webhook. It is
separate from `last_deployed_sha`, because seeing a commit is not deploying it.

| Situation | Poller |
|---|---|
| `polled_sha` is empty | record the head, deploy nothing |
| head equals `polled_sha` or `last_deployed_sha` | nothing |
| any other head | record it, then deploy |

A verified webhook for the tracked branch records its commit whether or not it
deploys. Clear `polled_sha` when auto-deploy is switched on and when the repository
or branch changes, so an old value does not cause a surprise deploy.

One gap remains: a poll that reads the head in the seconds before the webhook for it
arrives still deploys a monorepo app for an unrelated change. The cost is one
needless build. Say so in the comment.

## Steps

1. Add the interface and types.
2. Implement it in a new file, `internal/orchestrator/k8s/remotes.go`:
   - Return early on an empty list.
   - Call `ensureBuildNamespace`.
   - Create one Secret for the pass holding each key under an index (`key-0`,
     `key-1`) plus `buildPasswdLine()`. Delete it afterwards on a detached
     context, as `Build` does with its key.
   - Create one Job with `fenceStep()` as an init container and one main container
     using `gitImage`, `hardened(buildUID)` and `bounded(...)`.
   - Set `backoffLimit: 0`, an active deadline and a TTL.
   - Pass URLs, refs and ids as environment variables. Never insert them into the
     script text.
   - Give each repository its own limit with `timeout 15 git ls-remote ...`. Set
     `GIT_TERMINAL_PROMPT=0` so a private https repository fails instead of
     waiting for a password.
   - Use the clone step's `GIT_SSH_COMMAND`, naming that entry's own key file.
   - Print one line per repository: index, tab, `ok` or `err`, tab, value. For an
     error, print the last line of stderr with any `user:password@` removed, using
     the clone step's `sed` expression.
3. Rewrite `pollOnce`:
   - Assert `s.orch.(orchestrator.RemoteReader)`.
   - Build one request list from all auto-deploy apps, using `deployKeyFor` for
     each key.
   - Make one call.
   - Log a warning for each entry that has an error, naming the app and reason.
4. Scale the pass limit with the number of repositories and keep it below
   `PollInterval`. Read a few at once inside the script if needed.
5. Delete `lsRemote`, `parseLsRemote`, `envKey` and `pollImage`. Move their useful
   tests to the new parser.
6. Migration: add `polled_sha text NOT NULL DEFAULT ''` to `apps`. No backfill: an
   empty value is what makes the first pass a baseline. Apply the table above in
   `pollOnce`, and record the commit in `deployFromPush` after the signature and
   branch checks.
7. Update `RunPoller`'s startup message, its comment, and section 4.5 of
   `ARCHITECTURE.md`.

## Tests

- **One Job:** three apps owned by two teams produce one call containing three
  requests. This must fail on the old code.
- **Same name:** two teams each with an app called `api` get their own results.
- **First pass:** an app with an empty `polled_sha` is recorded and not deployed. The
  next new head deploys.
- **Declined push:** a push outside the app's subdirectory, followed by a poll that
  reports the same head, starts nothing.
- **Switching on:** auto-deploy turned off, commits pushed, turned on again: the next
  pass deploys nothing.
- **The pod can start:** the Job built by the k8s package has a non-root
  `runAsUser`. Check the pod spec itself.
- **Keys:** a private app's key is mounted with mode `0400` and appears in no
  environment variable. The Secret is deleted after success and after failure.
- **One bad repository:** an error on one entry leaves the others deployable.
- **Credentials:** an error containing `https://user:token@host` is logged without
  the token.

**Tempting wrong version:** adding `RunAsUser: 1000` to the existing task. The pod
starts, but there is still one Job per app and private repositories still fail.
The first two tests must catch it.

## Done when

- [ ] A pass over any number of apps creates one Job
- [ ] On a local cluster, a commit to a public repository deploys through polling
- [ ] On a local cluster, a commit to a private repository deploys through polling
- [ ] Upgrading an install with working webhooks starts no deploys by itself
- [ ] A repository that cannot be read is logged with a reason
- [ ] No Job or Secret is left behind after a pass
