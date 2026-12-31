#!/bin/sh
# Runs ozymandis-backup against real storage and a real Postgres, inside the
# image test.Dockerfile builds. `make test-control-plane-backup` starts it.
set -u
FAILED=0
T0=$(date +%s)
ok()  { printf '  ok   %3ss  %s\n' "$(($(date +%s) - T0))" "$*"; }
bad() { printf '  FAIL %3ss  %s\n' "$(($(date +%s) - T0))" "$*"; FAILED=1; }
is()  { if [ "$2" = "$3" ]; then ok "$1"; else bad "$1: got '$2', want '$3'"; fi; }

# Characters that break a script that splices or sources instead of parsing.
PW='p@ss:w/$rd%'
PW_URL='p%40ss%3Aw%2F$rd%25'
RP='rest$ic `pw'
B=ozymandis-backup
LIVE=ozymandis_command_center

# Nothing here survives the container, so do not wait for the disk.
for c in /etc/postgresql/*/main/conf.d; do echo 'fsync = off' > "$c/test.conf"; done
service postgresql start >/dev/null 2>&1
i=0; until su postgres -c 'psql -tAc "select 1"' >/dev/null 2>&1; do i=$((i+1)); [ $i -gt 40 ] && exit 1; sleep 0.5; done
su postgres -c psql >/dev/null <<SQL
CREATE ROLE ozymandis LOGIN PASSWORD '$PW';
CREATE DATABASE $LIVE OWNER ozymandis;
SQL
q() { PGPASSWORD="$PW" psql -h 127.0.0.1 -U ozymandis -tA -d "$1" -c "$2" 2>&1; }
q $LIVE "create table apps(id int primary key, name text, sealed bytea);
 insert into apps select g, 'app-'||g, decode(md5(g::text),'hex') from generate_series(1,5000) g" >/dev/null
SUM="select count(*)||':'||md5(string_agg(id||name||encode(sealed,'hex'), ',' order by id)) from apps"
WANT=$(q $LIVE "$SUM")

mkdir -p /etc/ozymandis
echo "OZYMANDIS_DATABASE_URL=postgres://ozymandis:${PW_URL}@127.0.0.1:5432/${LIVE}?sslmode=disable" > /etc/ozymandis/ozymandis.env
cat > /etc/ozymandis/backup.env <<EOF
# a comment
RESTIC_REPOSITORY=${REPO}
RESTIC_PASSWORD=${RP}
AWS_ACCESS_KEY_ID=oztest
AWS_SECRET_ACCESS_KEY=oztest123
EOF
chmod 0644 /etc/ozymandis/backup.env
$B run >/tmp/o 2>&1 && bad "a readable settings file was accepted" || ok "a settings file others can read is refused"
chmod 0600 /etc/ozymandis/backup.env

# Recording wrappers: whatever ps would have shown.
mkdir -p /wrap
for c in pg_dump pg_restore restic psql; do
	real=$(command -v $c)
	printf '#!/bin/sh\nprintf "%%s\\n" "$0 $*" >> /tmp/args\nexec %s "$@"\n' "$real" > /wrap/$c
done
chmod 755 /wrap /wrap/*; touch /tmp/args; chmod 666 /tmp/args
export PATH=/wrap:$PATH

snaps() { $B list 2>/dev/null | grep -c ozymandis-control-plane; }

$B run >/tmp/o 2>&1 && ok "run" || { bad "run"; cat /tmp/o; }
is "one snapshot after one run" "$(snaps)" 1

mv /wrap/pg_dump /wrap/pg_dump.ok
# Writes a real beginning, then dies as an OOM kill would.
cat > /wrap/pg_dump <<'W'
#!/bin/sh
for a; do [ "${prev:-}" = -f ] && out=$a; prev=$a; done
/wrap/pg_dump.ok "$@"; head -c 2000 "${out:-/dev/stdout}" > /tmp/part 2>/dev/null
[ -n "${out:-}" ] && cat /tmp/part > "$out"
kill -9 $$
W
chmod 755 /wrap/pg_dump
$B run >/tmp/o 2>&1 && bad "a dump that died was reported as a success" || ok "a dump that dies fails the run"
is "and adds no snapshot" "$(snaps)" 1
mv /wrap/pg_dump.ok /wrap/pg_dump

cp /etc/ozymandis/backup.env /tmp/env
sed -i 's/^AWS_SECRET_ACCESS_KEY=.*/AWS_SECRET_ACCESS_KEY=wrong/' /etc/ozymandis/backup.env
$B run >/tmp/o 2>&1 && bad "a wrong storage key was accepted" || ok "a wrong storage key fails"
grep -q 'cannot open the backup repository' /tmp/o && ok "and says what to check" || { bad "unclear message"; cat /tmp/o; }
sed 's/^RESTIC_PASSWORD=.*/RESTIC_PASSWORD=wrong/' /tmp/env > /etc/ozymandis/backup.env
$B run >/tmp/o 2>&1 && bad "a wrong repository password was accepted" || ok "a wrong repository password fails"
cat /tmp/env > /etc/ozymandis/backup.env

$B restore latest --target-db copy >/tmp/o 2>&1 && ok "restore into a new database" || { bad "restore"; cat /tmp/o; }
is "the copy matches" "$(q copy "$SUM")" "$WANT"

q $LIVE "delete from apps where id > 10" >/dev/null
$B restore latest --target-db $LIVE >/tmp/o 2>&1 && bad "the live database was replaced without --replace" || ok "the live database is refused without --replace"
is "and left alone" "$(q $LIVE 'select count(*) from apps')" 10
printf '#!/bin/sh\nexit 0\n' > /wrap/systemctl; chmod 755 /wrap/systemctl
$B restore latest --target-db $LIVE --replace >/tmp/o 2>&1 && bad "replaced under a running service" || ok "--replace is refused while the service runs"
printf '#!/bin/sh\nexit 3\n' > /wrap/systemctl
$B restore latest --target-db $LIVE --replace >/tmp/o 2>&1 && ok "--replace with the service stopped" || { bad "--replace"; cat /tmp/o; }
is "the live database matches the backup" "$(q $LIVE "$SUM")" "$WANT"
old=$(su postgres -c "psql -tAc \"select datname from pg_database where datname like 'ozymandis_before_%'\"")
is "the replaced database is kept" "$(q "$old" 'select count(*) from apps')" 10

su postgres -c "dropdb $LIVE"
$B restore latest --target-db $LIVE >/tmp/o 2>&1 || { bad "restore after losing the database"; cat /tmp/o; }
is "a lost database comes back whole" "$(q $LIVE "$SUM")" "$WANT"

$B run --tag pre-upgrade >/tmp/o 2>&1 && ok "run with a tag" || { bad "tagged run"; cat /tmp/o; }
$B run >/tmp/o 2>&1 || bad "third run"
is "a backup taken before an upgrade outlives the night" "$($B list 2>/dev/null | grep -c pre-upgrade)" 1
$B check >/tmp/o 2>&1 && ok "check" || { bad check; cat /tmp/o; }

for s in "$PW" "$PW_URL" "$RP" oztest123; do
	grep -qF -- "$s" /tmp/args && bad "a password was visible in ps" || ok "a password is never an argument"
done
[ -s /tmp/args ] && ok "($(wc -l </tmp/args) commands recorded)" || bad "the wrappers recorded nothing"
is "no dump is left behind" "$(ls /var/tmp | grep -c ozymandis)" 0
exit $FAILED
