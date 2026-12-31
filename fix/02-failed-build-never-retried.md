# 02 A failed build is never retried

| | |
|---|---|
| Branch | `fix/deploy-retry` |
| Needs | 01 |
| Main files | `internal/app/webhook_service.go`, `internal/app/webhook.go`, `internal/app/poll.go`, `internal/app/service.go`, `internal/store/queries/apps.sql` |

## Problem

`deployFromPush` and `deployFromPoll` store the commit in `last_deployed_sha`
before the deploy starts. That stops a second delivery from starting a second
build, which is right. But the value stays when the build fails.

After a failure, `ShouldDeploy` answers "this commit is already deployed" and the
poller skips it. A brief registry or network fault therefore leaves the app on the
old version until somebody presses Redeploy or pushes again.

There is a second, smaller fault. The build clones the head of the branch, which
may be newer than the commit in the webhook, so the stored commit can be wrong.

## Confirm first

- `SetAppLastDeployedSHA` is called in two places, both before `Redeploy`.
- Nothing clears or corrects the value when a deploy fails.

## Design

Keep two facts apart:

- `last_deployed_sha`: the commit that is live. Written only after a successful
  apply, from the commit the build reported.
- `attempted_sha`, `attempted_at`, `attempt_count`: the commit last tried by a
  push or a poll.

The rules for starting a deploy of commit X:

| Situation | Webhook | Poller |
|---|---|---|
| X is live | no | no |
| X is being deployed now | no | no |
| X was tried and failed | yes | yes, after a delay, at most 3 tries in total |
| X was never tried | yes | as file 01: only when it is a new head |

File 01's `polled_sha` stops the poller acting twice on one head. A commit that was
tried and failed is the exception: when `attempted_sha` equals the head, the poller
follows this table and ignores `polled_sha`.

A person redelivering a webhook has asked for a retry, so it always gets one. The
poller must have a limit: a commit that cannot compile would otherwise be rebuilt
every five minutes for ever. Wait 5 minutes after the first failure and 30 after
the second. After the third, log that it stopped and say how to retry.

## Steps

1. Migration: add `attempted_sha text NOT NULL DEFAULT ''`,
   `attempted_at timestamptz` and `attempt_count integer NOT NULL DEFAULT 0` to
   `apps`. No backfill: existing values of `last_deployed_sha` stay as they are.
2. Add a query, `ClaimDeployAttempt`, that applies the table above in **one**
   `UPDATE ... RETURNING`:
   - Refuse when `last_deployed_sha` equals the commit.
   - Refuse when `attempted_sha` equals it and the app has a deployment with
     status `running`.
   - Refuse when `attempted_sha` equals it and `attempted_at` is under a minute
     old. This covers the gap before the deployment row exists.
   - For the poller, also apply the delay and the limit. Pass them as parameters.
   - On success set the commit and time, and either add one to the count or reset
     it to 1 for a new commit.

   No row back means "do not deploy". One statement matters because GitHub can
   deliver twice at once and several replicas may poll.
3. Add a query, `SetAppDeployedSHA`, guarded like `SetBuiltImage`: it writes only
   while the deployment that produced it is current. It also clears the attempt
   columns when the attempted commit is the one that went live.
4. Get the built commit from `runBuild`, which already receives
   `result.CommitSHA`, to the end of `deployInBackground`. Call the new query after
   `apply` succeeds and before `finishDeployment`. This covers a manual redeploy as
   well.
5. Replace both `SetAppLastDeployedSHA` calls with the claim. Keep `ShouldDeploy`
   a pure function for branch, path and "already live" checks.
6. If `Redeploy` returns an error before a deployment exists, set `attempted_at`
   back so the next try is not refused by the one-minute rule.
7. Return a clear reason for each refusal: already live, already deploying, or
   waiting to retry. The webhook's response and the log both show it.
8. Remove `SetAppLastDeployedSHA` if nothing else uses it.

A deploy that applied but never became ready keeps `last_deployed_sha`. The image
was built and applied, and trying the same commit again would not help.

## Tests

Use the database and a builder that can be told to fail.

- Build fails, same delivery arrives again: a second build starts. **Fails on the
  old code.**
- Build still running, same delivery arrives again: no second build.
- Build succeeds, same delivery arrives again: no second build.
- Two identical deliveries at the same moment: exactly one build. Use goroutines
  against the real database.
- The webhook names commit A and the build reports B: B is stored.
- The poller stops after three failures, and a new commit resets the count.
- The process stops mid-build, `ReconcileBuilds` settles it as failed, and the
  next poll retries.
- A deploy replaced by a newer one does not overwrite the newer one's commit.

**Tempting wrong version:** moving `SetAppLastDeployedSHA` to after the deploy
starts, or clearing it on failure. The first lets two builds start. The second
rebuilds a broken commit for ever.

## Done when

- [ ] A redelivery after a failed build starts a new one
- [ ] The poller retries a failure at most twice and then says it has stopped
- [ ] `last_deployed_sha` always names a commit that was applied
- [ ] No sequence of duplicate deliveries starts two builds of one commit
- [ ] Section 4.6 of `ARCHITECTURE.md` describes the new rules
