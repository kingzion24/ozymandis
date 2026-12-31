#!/usr/bin/env bash
#
# Does an install work? K3s, an ingress controller and Postgres, all in
# containers and thrown away afterwards, and the binaries built from this
# checkout. It needs Docker, Go, curl and k3d. No accounts, and nobody to press
# Enter.
#
#   make e2e              image apps only: a few minutes, on every pull request
#   make e2e-full         adds builds, private repositories and backups
#   KEEP=1 make e2e       leaves it all running afterwards, to look around in
#
# The unit tests use a fake Kubernetes that accepts any object and runs nothing.
# So each check here ends at what a person gets: the response at an app's
# address, or the exit code of an oz command. "The API says it is active" is not
# a check, because that is the claim being tested.

set -uo pipefail

# shellcheck source=build/e2e/lib.sh
. "$(dirname "$0")/lib.sh"

# namespace APP
namespace() { api GET "/apps/$1" | field namespace; }

# set_greeting APP TEXT — changes what an app answers, and waits to see it.
set_greeting() {
	oz secrets set --app "$1" "GREETING=$2" && until_ok 90 answers "$1" "$2"
}

# ------------------------------------------------------------------- checks ---

deploys_and_answers() { create web "first"; }

# A request every 100 ms while a slow starter is replaced. Its start takes 8
# seconds, so sending it traffic too early loses about 80. One second's worth is
# let through: Kubernetes takes the old pod out of service and stops it at the
# same time, and a few requests can still be on their way to it.
start_is_covered() {
	create slow "before" || return 1
	(
		while [ ! -e "$WORK/stop" ]; do
			visit slow >"$WORK/answer" 2>/dev/null
			grep -qxE 'before|after' "$WORK/answer" || echo dropped >>"$WORK/drops"
			echo x >>"$WORK/requests"
			sleep 0.1
		done
	) &
	local loop=$! status=0
	: >"$WORK/drops"
	oz secrets set --app slow START_DELAY=8 GREETING=after || status=1
	until_ok 90 answers slow after || status=1
	until_ok 60 rolled_out slow || status=1
	touch "$WORK/stop"; wait "$loop"
	local n; n="$(wc -l <"$WORK/drops")"
	echo "$n of $(wc -l <"$WORK/requests") requests dropped during a redeploy"
	[ "$status" -eq 0 ] && [ "$n" -le 10 ]
}
rolled_out() { api GET "/apps/$1/status" | grep -q '"rollout_complete":true'; }

# An app that cannot start has to say why where somebody would look: oz status,
# which prints this message.
says_why() { api GET "/apps/$1/status" | field message | grep -qiE "$2"; }

missing_image_says_why() {
	api POST /apps -d '{"name":"missing","source":"image","port":80,"replicas":1,
		"image":"registry.e2e.test/no/such-image:1"}' >/dev/null || return 1
	until_ok 45 says_why missing 'pull|image' || { oz status --app missing | tail -1; return 1; }
}

# The app listens on 8080. Reached or not, it used to count as deployed.
port_decides_readiness() {
	local app
	for app in misplaced:9999 worker:0; do
		api POST /apps -d "{\"name\":\"${app%:*}\",\"source\":\"image\",\"image\":\"$APP_IMG\",
			\"port\":${app#*:},\"replicas\":1}" >/dev/null || return 1
	done
	until_ok 60 rolled_out worker || { echo "a worker with no port never became ready"; return 1; }
	until_ok 45 says_why misplaced 'listening on port 9999' || { oz status --app misplaced | tail -1; return 1; }
	if rolled_out misplaced; then echo "nothing listens on its port, and it is called ready"; return 1; fi
}

# The answer comes from the variable, so a new answer is the process having it.
secret_reaches_the_process() { set_greeting web "second"; }

# The app from this check is left for the next one, which asks what it says.
root_image_is_refused() {
	api POST /apps -d '{"name":"rooted","source":"image","port":80,"replicas":1,
		"image":"nginx:1.27-alpine@sha256:65645c7bb6a0661892a8b03b89d0743208a18dd2f3f17a54ef4b76fb8e2f2a10"}' >/dev/null || return 1
	until_ok 90 refused rooted || return 1
	if visit rooted | grep -q 'Welcome to nginx'; then echo "it is running as root"; return 1; fi
}
refused() { kube get pods -n "$(namespace "$1")" --no-headers </dev/null | grep -q CreateContainerConfigError; }

root_image_says_why() {
	until_ok 20 says_why rooted 'root' || { oz status --app rooted | tail -1; return 1; }
}

volume_survives_a_redeploy() {
	dash /apps/web/storage -d name=data -d mount_path=/data -d size_gb=1 >/dev/null || return 1
	until_ok 90 oz exec --app web -- sh -c 'echo kept >/data/file' 2>/dev/null || return 1
	set_greeting web "third" || return 1
	until_ok 60 rolled_out web || return 1
	[ "$(oz exec --app web -- cat /data/file | tr -d '\r')" = kept ]
}

# Two installs' worth of owners on one cluster, which is what two teams are to
# the network policy. The same-owner half is what makes the other half mean
# something: a probe that never works would pass it.
teams_are_apart() {
	start_control_plane two "$CP2_PORT" owner-two || return 1
	local ns first="$TOKEN" first_port="$CP_PORT" url created
	ns="$(namespace web)"; url="http://web.$ns.svc.cluster.local/"
	TOKEN="$(sign_in two "$CP2_PORT")"
	CP_PORT="$CP2_PORT"
	create theirs "theirs"; created=$?
	TOKEN="$first" CP_PORT="$first_port"
	[ "$created" -eq 0 ] || return 1

	until_ok 30 oz exec --app slow -- wget -q -T 5 -O /dev/null "$url" \
		|| { echo "an app cannot reach another app of its own team"; return 1; }
	if oz --context two exec --app theirs -- wget -q -T 5 -O /dev/null "$url"; then
		echo "another team's app reached this one"; return 1
	fi
}

# The "Web service and Postgres" template, and the connection string it gives its
# web app, used from an app that has a client in it.
postgres_connects() {
	dash /templates -d template=postgres-app -d stack=shop >/dev/null || return 1
	until_ok 90 oz exec --app shop-web -- printenv DATABASE_URL >"$WORK/dsn" 2>/dev/null || return 1
	oz secrets set --app slow "DATABASE_URL=$(tr -d '\r\n' <"$WORK/dsn")" || return 1
	until_ok 90 query 'create table if not exists t(n int)' >/dev/null 2>&1 || { query 'select 1'; return 1; }
	query 'insert into t values (42)' >/dev/null
	[ "$(query 'select max(n) from t')" = 42 ]
}
# shellcheck disable=SC2016 # $DATABASE_URL is the container's
query() { oz exec --app slow -- sh -c 'psql "$DATABASE_URL" -v ON_ERROR_STOP=1 -Atc "$0"' "$1" | tr -d '\r'; }

exit_code_comes_back() {
	oz exec --app web -- sh -c 'exit 42'
	local code=$?
	[ "$code" -eq 42 ] || { echo "oz exited $code, want 42"; return 1; }
	oz exec --app web -- true
}

failed_release_changes_nothing() {
	printf 'name = "slow"\n[deploy]\nrelease_command = "sh -c \\"echo migration broke; exit 1\\""\n[env]\n' \
		>"$WORK/slow/ozymandis.toml"
	if deploy slow; then echo "oz called a failed release a success"; return 1; fi
	api GET '/apps/slow/deployments?limit=1' | grep -q 'migration broke' \
		|| { echo "the release's output is not in the deployment"; return 1; }
	answers slow after || { echo "the old version stopped answering: $(visit slow)"; return 1; }
	printf 'name = "slow"\n[deploy]\nrelease_command = ""\n' >"$WORK/slow/ozymandis.toml"
	deploy slow
}

# Killed, not stopped: what running out of memory or a power cut does. A deploy
# may honestly take most of an hour, so the record is made to look old enough for
# the control plane to conclude, when it comes back, that nothing is driving it.
restart_mid_deploy_settles() {
	printf 'name = "slow"\n[deploy]\nrelease_command = "sleep 15"\n' >"$WORK/slow/ozymandis.toml"
	(cd "$WORK/slow" && oz deploy) || return 1
	until_ok 30 release_running || return 1
	kill -9 "$(cat "$WORK/one.pid")"
	docker exec "$ID-pg" psql -qU postgres one -c \
		"UPDATE deployments SET started_at = now() - interval '1 hour' WHERE status = 'running'" || return 1
	start_control_plane one "$CP_PORT" owner-one || return 1
	until_ok 60 deployment_finished slow || {
		api GET '/apps/slow/deployments?limit=1' | cut -c1-300; echo
		echo "the deployment never finished"; return 1
	}
	answers slow after
}
release_running() { kube get pods -A --no-headers </dev/null | grep -E 'release|task' | grep -q Running; }
deployment_finished() { api GET "/apps/$1/deployments?limit=1" | grep -q '"finished":true'; }

# ---------------------------------------------------------------------- run ---

if [ -n "${FULL:-}" ]; then
	# shellcheck source=build/e2e/full.sh
	. "$HERE/full.sh"
	before_cluster=full_before
fi
install_up

check "An image app deploys and answers at its address" deploys_and_answers
check "A slow starter gets no requests until it listens" start_is_covered
check "An image that does not exist says why" missing_image_says_why
check "An app on the wrong port is not called ready, and a worker with none is" port_decides_readiness
check "Changing a secret reaches the running process" secret_reaches_the_process
check "An image that runs as root is refused" root_image_is_refused
check "An image that runs as root says why it was refused" root_image_says_why
check "A volume attaches to a running app and survives a redeploy" volume_survives_a_redeploy
check "One team's app cannot reach another team's" teams_are_apart
check "An app connects to a Postgres app with the string it was given" postgres_connects
check "oz exec returns the command's exit code" exit_code_comes_back
check "A failing release leaves the old version answering" failed_release_changes_nothing
check "A deploy interrupted by a crash is settled when the control plane is back" restart_mid_deploy_settles

if [ -n "${FULL:-}" ]; then
	full_after
	check "A private repository builds, and the build cannot read the registry's credential" private_dockerfile_build
	check "A repository with no Dockerfile builds" buildpack_build
	check "A signed webhook deploys, and a wrongly signed one is refused" webhook_deploys
	check "A rollback puts the version before back" rollback_goes_back
	known_fault "not written yet: publish it" "The image that takes app backups can be pulled by anybody" backup_image_is_public
	check "A database comes back from a backup" database_comes_back
	check "A volume comes back from a backup" volume_comes_back
	check "A push found by polling deploys" poll_deploys
fi

finish
