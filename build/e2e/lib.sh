# shellcheck shell=bash
#
# What the end-to-end tests share: an install of their own, thrown away at the
# end. K3s in a container, an ingress controller, Postgres, and the binaries
# built from this checkout. Sourced, never run.

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../.." && pwd)"

# Every version is pinned. A test that changes because something upstream did is
# a test that gets switched off.
K3D_VERSION=v5.8.3
K3S_IMG=rancher/k3s:v1.31.5-k3s1@sha256:53cf744fe2fabf140cee240d2db70d13a4f2d98f1a13c98f58f457f423096917
PG_IMG=postgres:16-alpine@sha256:e7642ac3e515e24afb33f63eb6a21f3326e4c0ae6110129f5ef206ee48502c93
TRAEFIK_CHART=39.0.9

K3D="${K3D:-k3d}"
DOMAIN=apps.e2e.test
ID="oz-e2e-$$"
APP_IMG="oz-e2e-app:$$"
WORK="$(mktemp -d)" || exit 1
export XDG_CONFIG_HOME="$WORK/config" # so that oz never sees your own sign-ins

pass=0; fail=0; expected=0
ok()   { printf '  \033[32mPASS\033[0m  %s\n' "$1"; pass=$((pass+1)); }
bad()  { printf '  \033[31mFAIL\033[0m  %s\n' "$1"; fail=$((fail+1)); }
step() { printf '\n\033[1m==>\033[0m %s \033[2m[%ss]\033[0m\n' "$1" "$SECONDS"; }
note() { printf '        %s\n' "$1"; }

# check TITLE FUNCTION — runs it, and shows what it printed only if it failed.
check() {
	step "$1"
	if "$2" >"$WORK/check.log" 2>&1; then ok "$1"; return; fi
	bad "$1"
	sed 's/^/        /' "$WORK/check.log" | tail -30
}

# known_fault FIX TITLE FUNCTION — a check that fails today because of a fault
# somebody has written down. When it starts passing the run fails, so that the
# mark is taken off and the check starts to count.
known_fault() {
	step "$2"
	if "$3" >"$WORK/check.log" 2>&1; then
		bad "$2: this now passes, so call it with check (it was waiting for fix $1)"
		return
	fi
	printf '  \033[33mKNOWN\033[0m %s (fix %s)\n' "$2" "$1"
	expected=$((expected+1))
	note "$(tail -1 "$WORK/check.log")"
}

# until_ok SECONDS COMMAND… — retries until it succeeds. The only way anything
# here waits: a fixed sleep is too short on a slow machine and wasted on a fast one.
until_ok() {
	local end=$((SECONDS + $1)); shift
	while ! "$@"; do
		[ "$SECONDS" -lt "$end" ] || { echo "gave up waiting for: $*"; return 1; }
		sleep 0.5
	done
}

die() { printf '\n%s\n' "$1" >&2; exit 1; }

# kubectl from inside the node, so that nobody has to have one. For looking only:
# what is under test is what a person can do with oz.
kube() { docker exec -i "k3d-$ID-server-0" kubectl "$@"; }

oz() { "$WORK/oz" "$@"; }

# visit APP — what somebody opening the app's address gets. Over https, which is
# how an app is served unless somebody chooses otherwise, and without checking
# the certificate: with no ACME resolver it is the ingress controller's own.
visit() {
	curl -sk -m 5 --resolve "$1.$DOMAIN:$EDGE_PORT:127.0.0.1" "https://$1.$DOMAIN:$EDGE_PORT/"
}
answers() { [ "$(visit "$1")" = "$2" ]; }

api() {
	local method="$1" path="$2"; shift 2
	curl -sS -m 30 -X "$method" -H "Authorization: Bearer $TOKEN" \
		-H 'Content-Type: application/json' "$@" "http://127.0.0.1:$CP_PORT/api/v1$path"
}

# page_text — what the last page said, without the markup.
page_text() { sed -e 's/<[^>]*>//g' -e 's/^[[:space:]]*//' "$WORK/page" | grep . | tail -20; }

# dash PATH… — posts a dashboard form, and prints the page that comes back.
dash() {
	local path="$1"; shift
	curl -sSL -m 600 -o "$WORK/page" -w '%{http_code}' -b "$WORK/one.jar" "$@" \
		"http://127.0.0.1:$CP_PORT$path" >"$WORK/code"
	if grep -q '^2' "$WORK/code"; then cat "$WORK/page"; return; fi
	{ echo "$path: HTTP $(cat "$WORK/code")"; page_text; } >&2
	return 1
}

# field NAME — the first string, number or boolean with that name in some JSON.
field() { grep -oE "\"$1\": ?(\"([^\"\\\\]|\\\\.)*\"|[^,}]*)" | head -1 | sed -E "s/^\"$1\": ?//; s/^\"(.*)\"$/\1/"; }

# deploy APP — converges $WORK/APP/ozymandis.toml, as a person would.
deploy() { (cd "$WORK/$1" && timeout "${DEPLOY_TIMEOUT:-120}" "$WORK/oz" deploy --watch); }

# create APP GREETING — creates it and waits until it answers.
create() {
	mkdir -p "$WORK/$1"
	printf 'name = "%s"\n' "$1" >"$WORK/$1/ozymandis.toml"
	api POST /apps -d "{\"name\":\"$1\",\"source\":\"image\",\"image\":\"$APP_IMG\",
		\"port\":8080,\"replicas\":1,\"env\":{\"GREETING\":\"$2\"}}" || return 1
	until_ok 90 answers "$1" "$2"
}

# ----------------------------------------------------------- control plane ---

# start_control_plane NAME PORT OWNER — the real binary, on this machine.
start_control_plane() {
	OZYMANDIS_DATABASE_URL="postgres://postgres:e2e@127.0.0.1:$PG_PORT/$1?sslmode=disable" \
	OZYMANDIS_ADDR="127.0.0.1:$2" OZYMANDIS_OWNER_ID="$3" OZYMANDIS_OWNER_NAME="$3" \
	OZYMANDIS_KUBECONFIG="$WORK/kubeconfig" OZYMANDIS_INGRESS_NAMESPACE=traefik \
	OZYMANDIS_APP_DOMAIN="$DOMAIN" OZYMANDIS_CERT_RESOLVER='' \
	OZYMANDIS_SUPERUSER_PASSWORD="$PASSWORD" OZYMANDIS_SECRET_KEY="$SECRET_KEY" \
	OZYMANDIS_EGRESS_ALLOW="${EGRESS_ALLOW:-}" \
		"$WORK/ozymandis" >>"$WORK/$1.log" 2>&1 &
	echo $! >"$WORK/$1.pid"
	disown # so that the shell says nothing when a check kills it
	until_ok 40 curl -sf -o /dev/null -m 2 "http://127.0.0.1:$2/healthz" \
		|| { tail -20 "$WORK/$1.log"; return 1; }
}

# sign_in CONTEXT PORT — signs in on the dashboard, makes an API token there and
# gives it to oz, which is the only way anybody gets one. Prints the token.
sign_in() {
	local jar="$WORK/$1.jar" token
	curl -sf -o /dev/null -c "$jar" --data-urlencode username=batman \
		--data-urlencode "password=$PASSWORD" "http://127.0.0.1:$2/sign-in" || return 1
	token="$(curl -sf -b "$jar" -d name=e2e "http://127.0.0.1:$2/settings/tokens" \
		| grep -oE 'oz_[A-Za-z0-9_-]{20,}' | head -1)"
	[ -n "$token" ] || { echo "no token on the page" >&2; return 1; }
	oz auth login --endpoint "http://127.0.0.1:$2" --token "$token" --name "$1" >&2 || return 1
	echo "$token"
}

# ------------------------------------------------------------- the install ---

diagnose() {
	printf '\n\033[1m==> What the cluster looked like\033[0m\n'
	mkdir -p "$LOGS"
	kube get pods -A -o wide >"$LOGS/pods.txt" 2>&1
	kube get events -A --sort-by=.lastTimestamp >"$LOGS/events.txt" 2>&1
	kube describe pods -A -l app.kubernetes.io/managed-by=ozymandis >"$LOGS/describe.txt" 2>&1
	local ns pod
	kube get pods -A --no-headers -l app.kubernetes.io/managed-by=ozymandis \
		-o custom-columns=N:.metadata.namespace,P:.metadata.name 2>/dev/null </dev/null \
	| while read -r ns pod; do
		kube logs -n "$ns" "$pod" --all-containers --prefix --tail=200 </dev/null
	done >"$LOGS/tasks.txt" 2>&1
	cp "$WORK"/*.log "$LOGS/" 2>/dev/null
	cat "$LOGS/pods.txt"
	tail -40 "$LOGS/events.txt"
	echo "--- control plane"; tail -40 "$WORK/one.log"
	echo; echo "All of it is in $LOGS"
}

cleanup() {
	local code=$?
	trap - EXIT INT TERM
	[ -n "${UP:-}" ] && { [ "$fail" -gt 0 ] || [ "$code" -ne 0 ]; } && diagnose
	if [ -n "${KEEP:-}" ] && [ -n "${UP:-}" ]; then
		echo "Kept: cluster $ID, files in $WORK. Remove with: $K3D cluster delete $ID; docker rm -fv $ID-pg"
		exit "$code"
	fi
	local p
	for p in "$WORK"/*.pid; do [ -e "$p" ] && kill "$(cat "$p")" 2>/dev/null; done
	docker ps -aq --filter "label=oz-e2e=$ID" | xargs -r docker rm -fv >/dev/null 2>&1
	"$K3D" cluster delete "$ID" >/dev/null 2>&1
	docker network rm "$ID" >/dev/null 2>&1
	docker rmi -f "$APP_IMG" "oz-e2e-git:$$" >/dev/null 2>&1
	rm -rf "$WORK"
	exit "$code"
}

install_up() {
	local c
	for c in docker go curl; do command -v "$c" >/dev/null || die "this needs $c"; done
	command -v "$K3D" >/dev/null || die "this needs k3d $K3D_VERSION: https://k3d.io (or set K3D to where it is)"
	LOGS="${LOGS:-$(mktemp -d -u)}"
	PASSWORD="$(head -c 18 /dev/urandom | base64 | tr -dc A-Za-z0-9)"
	SECRET_KEY="$(head -c 32 /dev/urandom | base64)"
	trap cleanup EXIT; trap 'exit 130' INT; trap 'exit 143' TERM

	step "Building the binaries and starting an install"
	docker network create "$ID" >/dev/null || die "could not create a network"
	(cd "$ROOT" && CGO_ENABLED=0 go build -o "$WORK/" ./cmd/ozymandis ./cmd/oz) &
	local build=$!
	docker build -q -t "$APP_IMG" "$HERE/app" >/dev/null &
	local image=$!
	docker run -d --quiet --name "$ID-pg" --label "oz-e2e=$ID" --network "$ID" -p 127.0.0.1::5432 \
		--tmpfs /var/lib/postgresql/data -e POSTGRES_PASSWORD=e2e "$PG_IMG" >/dev/null || die "no Postgres"
	PG_PORT="$(docker port "$ID-pg" 5432/tcp | head -1 | sed 's/.*://')"
	UP=1

	[ -z "${before_cluster:-}" ] || "$before_cluster"

	# Without K3s's own Traefik, as install.sh does it, and then with one of our
	# own, as install.sh tells people to.
	# shellcheck disable=SC2086
	"$K3D" cluster create "$ID" --image "$K3S_IMG" --network "$ID" --wait --timeout 180s \
		-p "127.0.0.1:0:443@loadbalancer" --k3s-arg '--disable=traefik@server:0' \
		--k3s-arg '--disable=metrics-server@server:0' \
		--kubeconfig-update-default=false --kubeconfig-switch-context=false \
		${K3D_EXTRA:-} >"$WORK/k3d.log" 2>&1 || { cat "$WORK/k3d.log"; die "K3s did not start"; }
	"$K3D" kubeconfig get "$ID" >"$WORK/kubeconfig"
	EDGE_PORT="$(docker port "k3d-$ID-serverlb" 443/tcp | head -1 | sed 's/.*://')"
	kube apply -f - >/dev/null <<EOF || die "could not install Traefik"
apiVersion: v1
kind: Namespace
metadata: {name: traefik}
---
apiVersion: helm.cattle.io/v1
kind: HelmChart
metadata: {name: traefik, namespace: kube-system}
spec:
  repo: https://traefik.github.io/charts
  chart: traefik
  version: $TRAEFIK_CHART
  targetNamespace: traefik
EOF

	wait "$build" || die "the build failed"
	wait "$image" || die "the test app's image failed to build"
	"$K3D" image import -c "$ID" "$APP_IMG" >"$WORK/import.log" 2>&1 || { cat "$WORK/import.log"; die "could not load the test app"; }

	until_ok 40 docker exec "$ID-pg" pg_isready -q -h 127.0.0.1 -U postgres || die "Postgres did not start"
	docker exec "$ID-pg" psql -qU postgres -c 'CREATE DATABASE one' -c 'CREATE DATABASE two' || die "no databases"
	CP_PORT=$((20000 + RANDOM % 20000)); CP2_PORT=$((CP_PORT + 1))
	start_control_plane one "$CP_PORT" owner-one || die "the control plane did not start"
	TOKEN="$(sign_in one "$CP_PORT")" || die "could not sign in"
	export OZ_CONTEXT=one
	# A 404 is Traefik itself saying it has no such app.
	until_ok 180 sh -c "[ \"\$(curl -sk -m 3 -o /dev/null -w '%{http_code}' https://127.0.0.1:$EDGE_PORT/)\" = 404 ]" \
		|| die "the ingress controller did not start"
}

# finish — the verdict, and the exit status.
finish() {
	printf '\n%s passed, %s failed, %s known faults, in %ss\n' "$pass" "$fail" "$expected" "$SECONDS"
	[ "$fail" -eq 0 ]
}
