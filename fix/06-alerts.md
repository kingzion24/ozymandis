# 06 Alerts

| | |
|---|---|
| Branch | `feat/alerts` |
| Needs | nothing |
| Main files | new `internal/alert`, `cmd/ozymandis/main.go`, `internal/app/service.go`, `internal/app/reconcile.go`, `internal/app/backup.go` |

## Problem

Email transports for SMTP and Resend are configured, checked at startup and passed
to the dashboard. Nothing calls `Send`. A failed deploy from a push, or a backup
that has failed every night for a month, is seen only by somebody who opens the
right page.

## Confirm first

Search for `.Send(` outside `internal/notify` and tests. There should be no caller.

## Design

A new package, `internal/alert`, takes events and delivers them. Callers report what
happened and never wait for delivery or fail because of it.

Two kinds of destination:

- **email**, through the existing `notify.Mailer`
- **webhook**, a JSON `POST` with a `text` field and a `content` field, which Slack
  and Discord accept respectively

First set of events:

| Event | Raised from |
|---|---|
| `deploy.failed` | `finishDeployment` with an error, `failRollout`, `settleBuild`, `ReconcileDeployments` |
| `deploy.recovered` | the first successful deploy after a failure |
| `backup.failed` | a new check in the reconciler |
| `backup.recovered` | the first success after a failure |
| `backup.overdue` | the last success is older than twice the schedule's interval |

Not alerts: a deploy replaced by a newer one, and a cluster that did not answer
once.

## Steps

1. Migration:
   - `alert_destinations`: `id`, `owner_id`, `kind`, `name`, `target_sealed`,
     `events text[]`, `enabled`, `last_error`, timestamps.
   - `alert_state`: `owner_id`, `key`, `status`, `since`, `last_sent_at`, with a
     primary key on owner and key. This is what prevents repeats, and it survives a
     restart.
2. Seal the target. A Slack or Discord webhook address is a credential. After it is
   saved, show only its host name.
3. Build the mailer whether or not accounts are enabled. It is currently inside the
   `AccountsEnabled` branch in `main.go`.
4. Implement `alert.Service.Raise(ctx, Event)`:
   - Update `alert_state` in one statement that says whether the status changed.
   - Send only on a change, and once a day while a failure continues.
   - Deliver from a small bounded queue. When it is full, drop and log.
   - Each delivery gets 10 seconds and up to three tries.
   - Store the last delivery error on the destination and show it on the page.
5. Give `app.Service` a narrow `Alerter` interface in `app.Options`. Nil means off.
6. Add `CheckBackups` to the reconciler, every 15 minutes. For each enabled policy
   read `ScheduleRuns` and raise by the last finished run. If the cluster does not
   answer, do nothing.
7. Webhook addresses come from a person and are fetched by the control plane:
   - Require `https`.
   - Do not follow redirects.
   - Check the resolved address when connecting, not only when saving, and refuse
     loopback, link-local, private and shared (`100.64.0.0/10`) ranges.
   - Do not show the response body to the user.
8. Add a Settings page for owners and admins: list, add, delete, and "Send a test".
   Mount it only when a secret key exists, like the other sealed settings.
9. Message content: the app, what failed, the reason, when, and a link if
   `OZYMANDIS_BASE_URL` is set. Never include a build log, a variable or a secret.

## Tests

- A failed deploy sends one message. The same app failing again sends no second
  one within a day.
- A success afterwards sends one recovery message.
- A replaced deploy sends nothing.
- A cluster that does not answer sends nothing.
- A destination that hangs does not delay `finishDeployment`.
- State survives a restart: a new service over the same database does not resend.
- An address that resolves to a private range is refused, including when the name
  resolved to a public one at save time.
- One team's events never reach another team's destination.

**Tempting wrong version:** calling `Send` inside `endDeployment`. It works until
the mail server is slow, and then every deploy is slow.

## Done when

- [ ] A failed deploy and a failed backup each reach a test destination
- [ ] "Send a test" reports success or the real error
- [ ] Nothing in the logs or the database shows a webhook address readable
- [ ] The line "No metrics or alerting" in `USER_GUIDE.md` is corrected

## Owner's step

Add a destination in Settings after the release is installed.
