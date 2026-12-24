# 07 Off-machine backup of the control plane

| | |
|---|---|
| Branch | `feat/control-plane-backup` |
| Needs | nothing |
| Main files | `install.sh`, `upgrade.sh`, `USER_GUIDE.md`, new `build/host/` |

## Problem

Apps can be backed up to storage off the server. The control plane's own database
is not. `upgrade.sh` dumps it to `/var/lib/ozymandis/backups`, only during an
upgrade and onto the same disk. If the server is lost, so is the record of every
app, domain, sealed secret, backup password and deploy key.

## Confirm first

- `backup_database` in `upgrade.sh` is the only thing that dumps this database.
- Nothing in `internal/app/backup.go` covers it.

## Design

A systemd timer on the host runs `pg_dump` into a restic repository every night. It
runs on the host and not in the cluster because Postgres is a host service, and
because a backup of the control plane should not depend on the control plane.

It has its own settings file. The destinations in the dashboard are stored in the
database this protects, so they cannot be read when it is lost.

`OZYMANDIS_SECRET_KEY` is **not** included. The dump holds secrets sealed with that
key, and keeping both together removes the protection. The owner stores the key
separately, and the tools remind them.

## Steps

1. Add `build/host/ozymandis-backup`, a POSIX `sh` script with these commands:
   - `run`: dump, store, apply retention.
   - `list`: show snapshots.
   - `restore <snapshot> --target-db NAME`: restore into a **new** database by
     default. Overwriting the live one needs `--replace` and a stopped service.
   - `check`: run `restic check`.
2. Read `/etc/ozymandis/backup.env`, owned by root with mode `0600`:

   ```
   RESTIC_REPOSITORY=s3:https://.../bucket/control-plane
   RESTIC_PASSWORD=...
   AWS_ACCESS_KEY_ID=...
   AWS_SECRET_ACCESS_KEY=...
   # Optional: fetched after each success, for a service that notices silence.
   HEALTHCHECK_URL=
   ```

3. Read the database address from `ozymandis.env` the way `upgrade.sh` does. Pass it
   to `pg_dump` through the environment, so no password appears in the process
   list.
4. A dump that dies halfway must never be stored as complete. POSIX `sh` has no
   dependable `pipefail`, so write the dump to a private temporary file with mode
   `0600`, check the exit status, then store it. Remove it with a trap.
5. Retention: 7 daily, 4 weekly, 6 monthly, matching `DefaultPolicy`.
6. Add `ozymandis-backup.service` and `ozymandis-backup.timer`. Use an odd minute, a
   randomised delay and `Persistent=true`, so a server that was off catches up.
7. `install.sh`:
   - Install `restic` with apt, the script and the units.
   - Enable the timer only when `backup.env` exists.
   - End by saying whether backups are on, and how to turn them on.
   - Remain safe to run again. Never overwrite `backup.env`.
8. `upgrade.sh`: install the script and units if they are missing, without enabling
   anything. If `backup.env` exists, also store the pre-upgrade dump.
9. Release and Pages: both scripts are published on their own, so the new files must
   reach the server. Put them in the release archive, and update the check in
   `release.yml` that names its contents.
10. In `USER_GUIDE.md`, write "Moving to a new server": install, restore the
    database, put back the env file with the original `OZYMANDIS_SECRET_KEY`, start,
    redeploy the apps, restore their volumes.

## Tests

Extend `make test-backup`, or add a target beside it, using MinIO and Postgres:

- Back up, drop the database, restore, and compare the rows.
- Kill `pg_dump` partway: the run fails and no snapshot is added.
- A wrong storage password gives a non-zero exit and a clear message.
- `restore` without `--replace` leaves the live database alone.
- `shellcheck` passes on the new script. Add it to CI.

**Tempting wrong version:** `pg_dump | restic backup --stdin` in plain `sh`. A failed
dump is stored as a good backup. The second test must catch it.

## Done when

- [ ] The full recovery in the guide was carried out on a clean virtual machine, and
      an app with a sealed secret came back working
- [ ] `systemctl list-timers` shows the timer after installing with a `backup.env`
- [ ] Installing without one says that backups are off
- [ ] No password appears in `ps`, the journal or a world-readable file

## Owner's steps

1. Create a bucket and a key that can reach only that bucket.
2. Fill in `/etc/ozymandis/backup.env`.
3. Store `OZYMANDIS_SECRET_KEY` and `RESTIC_PASSWORD` in a password manager.
