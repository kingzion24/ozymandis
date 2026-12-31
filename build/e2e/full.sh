# shellcheck shell=bash
#
# The slower checks: building from a private repository, everything that starts a
# deploy by itself, and losing data and getting it back. Sourced by smoke.sh when
# FULL=1; the install they run against has to be set up with full_before first.

REG_IMG=registry:2@sha256:a3d8aaa63ed8681a604f1dea0aa03f100d5895b6a58ace528858a7b332415373
# A small S3 server. Not MinIO, whose images are no longer on Docker Hub.
S3_IMG=versity/versitygw:v1.0.14@sha256:5192635d035301e7b7c46857a3bad8453d7b4253a8aac36e0be0f1cf30129984
GIT_IMG="oz-e2e-git:$$"
BACKUP_IMG="$(sed -n 's/^const Image = "\(.*\)"$/\1/p' "$ROOT/internal/backup/script.go")"
REG_PASSWORD="registry-$(head -c 12 /dev/urandom | base64 | tr -dc A-Za-z0-9)"

address() { docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$1"; }

# Services an install uses and does not run: a registry, a Git server and
# storage. They sit on a private network, so this is also a check that
# OZYMANDIS_EGRESS_ALLOW lets builds and backups through to them.
full_before() {
	docker build -q -t "$GIT_IMG" "$HERE/git" >/dev/null || die "the Git server's image failed to build"
	docker run -d --quiet --name "$ID-git" --label "oz-e2e=$ID" --network "$ID" "$GIT_IMG" >/dev/null || die "no Git server"
	docker run -d --quiet --name "$ID-s3" --label "oz-e2e=$ID" --network "$ID" --tmpfs /data \
		"$S3_IMG" --access e2e --secret e2esecret posix /data >/dev/null \
		&& docker exec "$ID-s3" mkdir -p /data/backups || die "no storage" # a bucket is a folder
	# The registry reads bcrypt, and Postgres can write it.
	until_ok 40 docker exec "$ID-pg" pg_isready -q -h 127.0.0.1 -U postgres || die "Postgres did not start"
	docker exec "$ID-pg" psql -qAtU postgres -c 'CREATE EXTENSION pgcrypto' \
		-c "SELECT 'pusher:' || crypt('$REG_PASSWORD', gen_salt('bf', 5))" >"$WORK/htpasswd" || die "no htpasswd"
	docker create --name "$ID-reg" --label "oz-e2e=$ID" --network "$ID" -e REGISTRY_AUTH=htpasswd \
		-e REGISTRY_AUTH_HTPASSWD_REALM=e2e -e REGISTRY_AUTH_HTPASSWD_PATH=/htpasswd "$REG_IMG" >/dev/null || die "no registry"
	docker cp -q "$WORK/htpasswd" "$ID-reg:/htpasswd" && docker start "$ID-reg" >/dev/null || die "no registry"

	REG="$(address "$ID-reg"):5000" GIT="$(address "$ID-git")" S3="http://$(address "$ID-s3"):7070"
	EGRESS_ALLOW="$(address "$ID-reg"),$(address "$ID-git"),$(address "$ID-s3")"
	printf 'mirrors:\n  "%s":\n    endpoint: ["http://%s"]\n' "$REG" "$REG" >"$WORK/registries.yaml"
	K3D_EXTRA="--registry-config $WORK/registries.yaml"
}

# The backup image is built from this checkout and put on the node under the name
# the code uses, so that a change to it is tested before it is published.
full_after() {
	docker build -q -t "$BACKUP_IMG" "$ROOT/build/backup" >/dev/null || die "the backup image failed to build"
	"$K3D" image import -c "$ID" "$BACKUP_IMG" >"$WORK/import.log" 2>&1 || { cat "$WORK/import.log"; die "could not load the backup image"; }
	dash /cluster/registry -d "host=$REG" -d repository=apps -d username=pusher \
		-d "password=$REG_PASSWORD" -d insecure=on >/dev/null || die "could not configure the registry"
}

# commit MESSAGE — reads a script on stdin, runs it in the working copy, commits
# and pushes. Prints the commit.
commit() {
	docker exec -i "$ID-git" sh -c "cd /work && sh -eu && git add -A && git commit -q --allow-empty -m '$1' \
		&& git push -q origin main && chown -R git /srv/app.git && git rev-parse HEAD"
}

# git_app APP SUBDIR — an app built from a folder of the private repository, with
# its deploy key installed.
git_app() {
	api POST /apps -d "{\"name\":\"$1\",\"source\":\"git\",\"repo_url\":\"ssh://git@$GIT/srv/app.git\",
		\"repo_branch\":\"main\",\"repo_subdir\":\"$2\",\"port\":8080,\"replicas\":1}" | grep -q '"namespace"' || return 1
	until_ok 120 deployment_finished "$1" || return 1 # has no key yet, so it cannot clone
	local key; key="$(api POST "/apps/$1/deploy-key" | field public)"
	[ -n "$key" ] || { echo "no deploy key came back"; return 1; }
	echo "$key" | docker exec -i "$ID-git" sh -c 'cat >>/home/git/.ssh/authorized_keys'
	mkdir -p "$WORK/$1"; printf 'name = "%s"\n' "$1" >"$WORK/$1/ozymandis.toml"
}

last_deployment() { api GET "/apps/$1/deployments?limit=1" | field id; }
build_log() { api GET "/apps/$1/deployments/$(last_deployment "$1")/build?tail=25" | field log | sed 's/\\n/\n/g'; }

# built APP TEXT — deploys it, and it answers.
built() {
	DEPLOY_TIMEOUT=900 deploy "$1" || { build_log "$1"; return 1; }
	until_ok 60 answers "$1" "$2"
}

# ------------------------------------------------------------------- checks ---

write_server() { # DIR TEXT
	cat <<EOF
mkdir -p $1
cat >$1/nginx.conf <<'CONF'
pid /tmp/p;
events {}
http {
  client_body_temp_path /tmp/b; proxy_temp_path /tmp/x; fastcgi_temp_path /tmp/f;
  uwsgi_temp_path /tmp/u; scgi_temp_path /tmp/s;
  server { listen 8080; location / { return 200 "$2\n"; } }
}
CONF
EOF
}

# The Dockerfile looks for the registry's credential from inside a build step,
# where a repository's own code runs. Searched for by a pattern, since the text
# itself would find this file.
private_dockerfile_build() {
	local auth; auth="$(printf 'pusher:%s' "$REG_PASSWORD" | base64 | tr -d '\n')"
	{
		write_server api one
		cat <<EOF
cat >api/Dockerfile <<'DOCKER'
FROM nginxinc/nginx-unprivileged:1.27-alpine
COPY nginx.conf /etc/nginx/nginx.conf
USER 0
RUN if grep -rqsE '[${REG_PASSWORD:0:1}]${REG_PASSWORD:1}|[${auth:0:1}]${auth:1:30}' / --exclude-dir=sys; then echo CREDENTIAL FOUND; exit 1; fi
USER 101
DOCKER
EOF
	} | commit "an api" || return 1
	git_app api api && built api one
}

# No Dockerfile: the builder has to work out what this is.
buildpack_build() {
	commit "a site" <<'EOF' || return 1
mkdir -p site
echo '{"name":"site","version":"1.0.0","scripts":{"start":"node server.js"}}' >site/package.json
echo 'require("http").createServer((q,s)=>s.end("node\n")).listen(process.env.PORT||8080)' >site/server.js
EOF
	git_app site site && built site node
}

webhook_deploys() {
	local page secret sha body good
	page="$(dash /apps/api/auto-deploy -d auto_deploy=on)" || return 1
	secret="$(echo "$page" | grep -oE 'Secret: [^<[:space:]]+' | head -1 | cut -d' ' -f2)"
	[ -n "$secret" ] || { echo "the page shows no secret"; return 1; }
	sha="$(write_server api two | commit "say two")" || return 1
	body="{\"ref\":\"refs/heads/main\",\"after\":\"$sha\",\"repository\":{\"full_name\":\"srv/app\"},\"commits\":[{\"modified\":[\"api/nginx.conf\"]}]}"
	deliver() { # SECRET — prints the status
		good="$(printf %s "$body" | docker exec -i "$ID-git" openssl dgst -sha256 -hmac "$1" | sed 's/.* //')"
		curl -s -m 20 -o "$WORK/hook" -w '%{http_code}' -H 'X-GitHub-Event: push' \
			-H "X-Hub-Signature-256: sha256=$good" -d "$body" "http://127.0.0.1:$CP_PORT/webhooks/github"
	}
	local before; before="$(last_deployment api)"
	[ "$(deliver wrong-secret)" = 401 ] || { echo "a wrong signature was not refused: $(cat "$WORK/hook")"; return 1; }
	[ "$(last_deployment api)" = "$before" ] || { echo "a wrong signature started a deploy"; return 1; }
	case "$(deliver "$secret")" in 2*) ;; *) cat "$WORK/hook"; return 1 ;; esac
	until_ok 300 answers api two || { build_log api; return 1; }
}

# The webhook has just replaced one with two.
rollback_goes_back() {
	local start=$SECONDS
	oz rollback --app api --watch || return 1
	until_ok 30 answers api one || { echo "rolled back, and it answers: $(visit api)"; return 1; }
	echo "back in $((SECONDS - start))s"
	api GET '/apps/api/deployments?limit=1' | grep -q '"release_status":"skipped"'
}

# Nothing delivers this one, so only a poll can find it. Polls are five minutes
# apart. The first may only be taking note of what the webhook already brought.
poll_deploys() {
	write_server api three | commit "say three" || return 1
	until_ok 960 answers api three || { grep -i poll "$WORK/one.log" | tail -5; build_log api; return 1; }
}

# The Restore button beside the newest snapshot, pressed.
listed() { grep -oE "name=\"$1\" value=\"[^\"]+\"" "$WORK/snapshots" | head -1 | cut -d'"' -f4; }

# back_up APP / restore APP
back_up() {
	dash "/apps/$1/backups/policy" -d enabled=on -d keep_daily=7 >/dev/null || return 1
	dash "/apps/$1/backups/run" -d target= | grep -q 'Backup taken' || { page_text; return 1; }
}
restore() {
	dash "/apps/$1/backups/snapshots" -d x=1 >"$WORK/snapshots" || return 1
	[ -n "$(listed snapshot)" ] || { echo "no snapshots are listed"; page_text; return 1; }
	dash "/apps/$1/backups/restore" -d "target=$(listed target)" -d "snapshot=$(listed snapshot)" | grep -q 'Restored' || { page_text; return 1; }
}

# Loading it above hides whether anybody else can have it. Asked the way a
# server with no credentials asks.
backup_image_is_public() {
	local repo="${BACKUP_IMG#ghcr.io/}" token
	token="$(curl -s -m 20 "https://ghcr.io/token?scope=repository:${repo%:*}:pull" | field token)"
	curl -sfI -m 20 -o /dev/null -H "Authorization: Bearer $token" \
		-H 'Accept: application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json, application/vnd.docker.distribution.manifest.list.v2+json' \
		"https://ghcr.io/v2/${repo%:*}/manifests/${repo##*:}" \
		|| { echo "$BACKUP_IMG cannot be pulled without signing in, so app backups fail on a new install"; return 1; }
}

database_comes_back() {
	dash /settings/backups -d "endpoint=$S3" -d bucket=backups -d region=us-east-1 -d access_key_id=e2e \
		-d secret_access_key=e2esecret -d repo_password=correct-horse-battery >/dev/null || return 1
	back_up shop-db || return 1
	query "delete from t" >/dev/null
	[ "$(query "select count(*) from t")" = 0 ] || { echo "the data was not deleted, so this proves nothing"; return 1; }
	restore shop-db || return 1
	[ "$(query 'select max(n) from t')" = 42 ] || { echo "restored, and the row is not there"; return 1; }
}

volume_comes_back() {
	back_up web || return 1
	oz exec --app web -- rm /data/file || return 1
	restore web || return 1
	until_ok 90 file_is_back
}
file_is_back() { [ "$(oz exec --app web -- cat /data/file 2>/dev/null | tr -d '\r')" = kept ]; }
