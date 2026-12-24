# 13 Tests against a real cluster

| | |
|---|---|
| Branch | `ci/real-cluster` |
| Needs | nothing; more useful the earlier it is done |
| Main files | new `build/e2e/smoke.sh`, new `.github/workflows/e2e.yml`, `Makefile` |

## Problem

Every Kubernetes test uses client-go's fake clientset. It does not validate objects,
run pods, apply security rules or enforce network policies. Comments in this repository
record bugs it could not show: the switch to `Recreate`, ssh failing without a `passwd`
line, and policies that apply seconds after a pod starts. Fix 01 is another.

`build/e2e/deploy-on-push.sh` is a good test, but it waits for a person to press Enter,
so CI cannot run it.

## Design

A script that needs no person and no outside account:

- K3s in a container, using k3d
- a `registry:2` container
- Postgres in a container
- a small git server container, for public and private repositories
- the real `ozymandis` and `oz` binaries, built from the branch

Two levels, because time matters:

- **smoke**, on every pull request, aiming for under 10 minutes: image apps only
- **full**, nightly and by hand: adds builds, private repositories, backups

## Steps

1. Add `build/e2e/lib.sh` for starting, waiting, asserting and cleaning up. Reuse the
   `ok`, `bad` and `step` helpers. Clean up with a trap, whatever happens.
2. Pin every version: k3d, the K3s image, the registry, Postgres and the git server.
3. Disable K3s's Traefik as `install.sh` does, then install Traefik so that ingress and
   `OZYMANDIS_INGRESS_NAMESPACE` are tested the way they are used.
4. Drive everything through `oz` and the API, as a user would. Use `kubectl` only to
   observe.
5. Wait for conditions with a time limit. No fixed sleeps.
6. On failure, print pods, events, the control plane's log and the task logs. A CI
   failure nobody can diagnose gets ignored.
7. Add `make e2e` and `make e2e-full`, so it runs on a laptop the same way.
8. Add the workflow. Upload logs when it fails.

## Smoke checks

1. An image app deploys and answers through the ingress.
2. A redeploy drops no requests while the new pod starts.
3. An image that does not exist ends as a failed deployment with a reason.
4. Changing a secret restarts the pod, and the process sees the new value.
5. A root image is refused, and the message says why.
6. Attaching a volume to a running app works, and its data survives a redeploy.
7. One team's pod cannot reach another team's pod; the same owner's can.
8. A Postgres app starts, and another app connects using its connection string.
9. `oz exec` returns the command's exit code.
10. A failing release command leaves the old version serving.
11. The control plane restarts in the middle of a deploy, and the deployment does not
    stay `running` for ever.

## Full checks

12. A Dockerfile build and a buildpack build both deploy.
13. A private repository deploys using a deploy key.
14. A push found by polling deploys. This covers fix 01.
15. A signed webhook deploys, and a wrongly signed one is refused.
16. The registry credential cannot be read from inside a Dockerfile step.
17. Backup, data loss, restore, for a database and for a volume.

Checks for features that do not exist yet belong to the fix that adds them. If a check
fails on today's code because of a known fault, mark it expected-to-fail with the fix's
number. An expected failure that passes must fail the run, so the mark gets removed.

**Tempting wrong version:** checking the deployment's status through the API and stopping
there. Check the response a visitor gets.

## Done when

- [ ] `make e2e` works from a clean checkout with only Docker, Go and k3d installed
- [ ] Breaking a security context on purpose turns it red
- [ ] It passes 10 times in a row. A test that fails at random will be switched off
- [ ] It leaves no containers or clusters behind, even when interrupted
