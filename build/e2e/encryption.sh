#!/usr/bin/env bash
#
# Is a secret readable in the database of a K3s that install.sh installs? Starts
# K3s with the arguments install.sh would use on a new server and on one that
# has a cluster, gives each a secret, stops it, and searches.
#
# The second is not encrypted, and is what proves that the search works.
#
#   make e2e-encryption        about a minute; needs only Docker

set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1
# shellcheck source=build/e2e/lib.sh
. build/e2e/lib.sh

ID="oz-enc-$$"
trap 'docker rm -fv "$ID-new" "$ID-old" >/dev/null 2>&1; docker volume rm "$ID-new" "$ID-old" >/dev/null 2>&1' EXIT

# install.sh's own function, so that this cannot agree with something else.
eval "$(sed -n '/^k3s_args() {/,/^}/p' install.sh)"
WORK="$(mktemp -d)"
args_new="$(K3S_DATA="$WORK/none" k3s_args)"
args_old="$(K3S_DATA="$WORK" k3s_args)"
mkdir "$WORK/cred"; touch "$WORK/cred/encryption-config.json"
args_kept="$(K3S_DATA="$WORK" k3s_args)"
rm -r "$WORK"
case "$args_old" in *encryption*) echo "FAIL  a server that has a cluster would be given: $args_old"; exit 1 ;; esac
[ "$args_kept" = "$args_new" ] || { echo "FAIL  an encrypted cluster would be started without its key: $args_kept"; exit 1; }

# holds NAME ARGS — how many files of the database have the secret in them.
holds() {
	local name="$ID-$1" value="find-me-$1-$RANDOM$RANDOM" i
	shift
	docker run -d --name "$name" --privileged --tmpfs /run --tmpfs /var/run \
		-v "$name:/var/lib/rancher/k3s" "$K3S_IMG" server "$@" \
		--disable coredns,servicelb,metrics-server,local-storage >/dev/null || return 1
	for i in $(seq 120); do
		docker exec "$name" kubectl create secret generic app "--from-literal=TOKEN=$value" >/dev/null 2>&1 && break
		[ "$i" -lt 120 ] || { echo "K3s did not start: $(docker logs "$name" 2>&1 | tail -3)" >&2; return 1; }
		sleep 1
	done
	docker stop -t 20 "$name" >/dev/null
	# Copied out and searched here: a grep that ends a line at a zero byte, as
	# the one in most small images does, finds nothing in a database.
	docker cp "$name:/var/lib/rancher/k3s/server/db" - | grep -caF -e "$value" -e "$(printf %s "$value" | base64 | cut -c1-24)"
	return 0
}

# shellcheck disable=SC2086
new="$(holds new $args_new)" && old="$(holds old $args_old)" || exit 1
[ "$old" -gt 0 ] || { echo "FAIL  the search does not find a secret that is stored as it is, so it proves nothing"; exit 1; }
[ "$new" -eq 0 ] || { echo "FAIL  a new server stores secrets readable ($args_new)"; exit 1; }
echo "PASS  a new server's database does not have the secret in it, and one without encryption does"
