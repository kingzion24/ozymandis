# 03 Default readiness check

| | |
|---|---|
| Branch | `fix/default-readiness` |
| Needs | nothing |
| Main files | `internal/orchestrator/k8s/app.go`, `internal/orchestrator/k8s/volume.go` |

## Problem

`container()` adds a readiness probe only when `spec.HealthPath` is set. A new app
has none, because `CreateInput` has no such field.

Without a readiness probe, Kubernetes treats a container as ready as soon as it
starts. During a deploy it sends traffic to the new pod and removes the old one
before the new process is listening, so visitors get errors on every deploy. An
app listening on the wrong port is also reported as a successful deploy, because
`RolloutComplete` counts available replicas.

## Confirm first

- `container()` has no `else` branch for a missing health path.
- `TestNoHealthPathMeansNoProbes` in `scoping_test.go` asserts that no probe is
  added. It gives no reason beyond "asked for none". This file changes that
  decision on purpose, so replace the test: a TCP readiness probe, and still no
  liveness probe.

## Design

When an app has a port and no health path, probe the port with a TCP connection.
It proves only that something is listening, which is what is needed before sending
traffic.

- Readiness only. Never add a liveness probe by default, because it restarts
  containers.
- It applies to internal apps too, including Postgres and Redis.
- No port, no probe.
- A health path still wins, unchanged.

## Steps

1. Beside `httpProbe`, add `tcpProbe(spec, failures)` using
   `corev1ac.TCPSocketAction()` and the app's port. Use a 5-second period for this
   one, since a 10-second period adds that much to every deploy.
2. In `container()`, use it when `HealthPath == ""` and `Port > 0`.
3. Update the text beside the health path field in `pages.templ` to say what
   happens when it is empty.
4. Update the probe section of `USER_GUIDE.md`. Add a row to its symptom table:
   pods never ready with no health path means nothing is listening on the app's
   port, or it is listening on `127.0.0.1` only.

## Effect on existing apps

- Each app's pod template changes, so each restarts once, on its next deploy or
  setting change. Say so in the pull request.
- An app whose configured port was wrong looked healthy before and will now fail
  its deploy. That is correct, but it needs a release note.
- A worker with a port set but nothing listening on it deployed before and will now
  fail. The fix is to set its port to 0. The rollout message and the release note
  must both say so.
- An app listening only on `127.0.0.1` fails the probe. It could not receive
  traffic before either.

## Tests

- Port, no health path: a TCP readiness probe on that port, no liveness probe.
  **Fails on the old code.**
- Health path set: the HTTP probe exactly as before.
- No port: no probe.
- Postgres and Redis get a TCP probe on their own ports.
- Applying the same spec twice gives an identical pod template.

**Tempting wrong version:** an HTTP probe on `/` by default. Many healthy apps
answer `/` with a redirect to login or a 404, and databases do not speak HTTP.

## Check on a real cluster

Deploy an image that waits 15 seconds before listening. Send a request every 100
ms while redeploying it. Before the fix some fail. After it, none should fail
because the app was still starting. Record both results in the pull request.

A few failures may remain as the old pod stops, because it can receive a request
just after being told to exit. That is a separate problem: report the number and
do not fix it here.

## Done when

- [ ] A redeploy of a slow-starting app drops no requests during startup
- [ ] An app listening on the wrong port ends as a failed deployment with a reason
- [ ] Database apps still deploy
- [ ] A worker with port 0 still deploys
