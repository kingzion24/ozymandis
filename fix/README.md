# Fixes

Work orders for Claude Code. Each file is one change, small enough for one
branch and one pull request. [`CLAUDE.md`](CLAUDE.md) holds the rules that apply
to all of them.

Written against commit `4b3af12`. The findings come from reading the code, not
from running it, so every file starts with a check that the problem is real.

## How to run one

From the repository root, start Claude Code and paste:

```
Read fix/CLAUDE.md, then do fix/01-poller-never-runs.md. Follow it step by step.
Confirm the problem first, write the failing test, then fix it. Stop when the
pull request is ready and tell me what you could not verify.
```

For the next one, change the file name. Do one at a time, and merge it before
starting the next: many of them touch the same functions.

## Order

The numbers are names, not the order. Work down this list.

Tick a box in the same pull request that finishes the work.

### Part 1: small, and protects what is running

- [x] [04 Default CPU and memory](04-default-resources.md)
- [x] [07 Off-machine backup of the control plane](07-control-plane-backup.md)
- [x] [10 Release workflow](10-release-workflow.md)
- [x] [08 Private network egress](08-private-network-egress.md)
- [x] [13 Tests against a real cluster](13-real-cluster-ci.md)

### Part 2: deploying

- [x] [01 The poller never runs](01-poller-never-runs.md)
- [x] [02 A failed build is never retried](02-failed-build-never-retried.md)
- [x] [03 Default readiness check](03-default-readiness.md)
- [ ] [05 Rollback](05-rollback.md)
- [ ] [06 Alerts](06-alerts.md)

### Part 3: upkeep

- [ ] [09 Kubernetes secrets encryption](09-secrets-encryption.md)
- [ ] [11 Retention and cleanup](11-retention.md)
- [ ] [12 Build cache](12-build-cache.md)
- [ ] [14 Documentation drift](14-docs-drift.md)

### Part 4: multi-cluster

Read [20 Overview and decisions](20-multi-cluster-overview.md) before any of
these. They must be done in order.

- [ ] [21 Groundwork](21-multi-cluster-groundwork.md)
- [ ] [22 Register a cluster](22-multi-cluster-register.md)
- [ ] [23 Deploy to a cluster](23-multi-cluster-deploy.md)
- [ ] [24 Operate every cluster](24-multi-cluster-operate.md)
- [ ] [25 Move a project](25-multi-cluster-move.md)

## What depends on what

| File | Needs first | Why |
|---|---|---|
| 02 | 01 | Retries from the poller only matter once the poller runs |
| 11 | 05 | Image cleanup must keep the images rollback can use |
| 21 | 01 | Both change how the poller reaches a cluster |
| 22 to 25 | the one before | Each builds on the last |
| 24 | 06 | Cluster alerts use the alert system |

Everything else can move. Doing 13 early is worthwhile: 03, 04, 05 and 08 all
change behaviour that the fake Kubernetes client cannot check.

## Steps only the owner can do

Claude Code prepares these and stops. It does not carry them out.

| File | Step |
|---|---|
| 06 | Choose where alerts go and enter the address |
| 07 | Create the storage bucket, enter its credentials, and store `OZYMANDIS_SECRET_KEY` somewhere other than the server |
| 09 | Turn on encryption on the existing server |
| 10 | Create the deploy user on the server and change the private network's access rule |
| 22 | Provide the second cluster's credentials |
| all | Merge, tag and release |
