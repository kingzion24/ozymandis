#!/bin/sh
#
# Ozymandis installer.
#
#   curl -sSL https://kingzion24.github.io/ozymandis/install.sh | sudo sh
#
# Provisions K3s, Postgres, and Ozymandis itself as a systemd unit on a fresh
# Debian or Ubuntu box. Safe to re-run: it replaces the binary and the unit and
# leaves the configuration file as it found it, adding only what is missing.
#
# Flags (when piped, pass them after `sh -s --`):
#   --version vX.Y.Z   install a specific release rather than the latest
#   --port N           listen port, default 8080; a re-run keeps the current one
#   --rotate-token     issue a new dashboard token instead of keeping the old one
#   --skip-k3s         do not install K3s; use the kubeconfig already present
#   --database-url URL use an existing Postgres instead of installing one
#   --help             print this and exit

set -eu

REPO="kingzion24/ozymandis"
INSTALL_DIR="/usr/local/bin"
CONF_DIR="/etc/ozymandis"
ENV_FILE="${CONF_DIR}/ozymandis.env"
K3S_KUBECONFIG="/etc/rancher/k3s/k3s.yaml"
K3S_DATA="/var/lib/rancher/k3s/server"
KUBECONFIG_DST="${CONF_DIR}/kubeconfig"
UNIT_DIR="/etc/systemd/system"
UNIT_FILE="${UNIT_DIR}/ozymandis.service"
BACKUP_ENV="${CONF_DIR}/backup.env"
SVC_USER="ozymandis"

# The Postgres role and database created for this install.
#
# Underscores rather than spaces, and the reason is not style. A database name
# is carried inside a connection URL, where a space has to arrive
# percent-encoded — "ozymandis%20command%20center" — and every psql, createdb,
# pg_dump and restore that ever touches it then needs the identifier quoted as
# well. The one that gets it wrong reports the database as not existing, which
# is a long way from the actual cause.
DB_ROLE="ozymandis"
DB_NAME="ozymandis_command_center"

VERSION=""
PORT="8080"
# Whether --port was passed. A re-run without it keeps the port the install is
# already on rather than moving the dashboard back to the default.
PORT_SET="no"
ROTATE_TOKEN="no"
SKIP_K3S="no"
DATABASE_URL=""
BINARY=""
FRESH_INSTALL="no"
SUPERUSER_NAME=""
SUPERUSER_PASSWORD=""
BACKUPS="missing"

# ---------------------------------------------------------------- output ----

say()  { printf '  %s\n' "$*"; }
step() { printf '\n\033[1m==>\033[0m %s\n' "$*"; }
warn() { printf '\033[33mwarning:\033[0m %s\n' "$*" >&2; }
die()  { printf '\033[31merror:\033[0m %s\n' "$*" >&2; exit 1; }

# ----------------------------------------------------------------- checks ---

# require_root refuses rather than re-executing under sudo. The script arrives
# on stdin, so there is nothing to hand a second interpreter — re-reading it
# would mean a second download, and a second download is a second thing that
# could differ from the one that was audited.
require_root() {
	[ "$(id -u)" = "0" ] || die "must run as root — pipe to \`sudo sh\` rather than \`sh\`"
}

require_platform() {
	[ -r /etc/os-release ] || die "cannot read /etc/os-release — unsupported system"

	# Sourced in a subshell, and that is load-bearing rather than tidy.
	#
	# /etc/os-release defines VERSION — which is also this script's own flag
	# variable. Sourcing it here overwrote the empty VERSION with the
	# distribution's, and resolve_version starts by returning early when VERSION
	# is already set. The one-liner install therefore skipped resolving the
	# latest release and asked GitHub for a tarball named after Ubuntu, failing
	# with a 404 that says nothing about the cause. --binary showed the same bug
	# harmlessly, as "Ozymandis 24.04.4 LTS (Noble Numbat) is running".
	#
	# Only the two fields actually wanted come back out, so nothing else in that
	# file — NAME, ID, PRETTY_NAME — can collide with a variable here either.
	# shellcheck disable=SC1091
	os_id=$( . /etc/os-release; printf '%s:%s' "${ID:-}" "${ID_LIKE:-}" )
	case "$os_id" in
		debian*|ubuntu*|*:*debian*|*:*ubuntu*) ;;
		*) die "only Debian and Ubuntu are supported, found '${os_id%%:*}'" ;;
	esac

	case "$(uname -m)" in
		x86_64|amd64)  ARCH="amd64" ;;
		aarch64|arm64) ARCH="arm64" ;;
		*) die "only amd64 and arm64 are supported, found '$(uname -m)'" ;;
	esac

	[ -d /run/systemd/system ] || die "systemd is required and is not running"
}

need_cmd() { command -v "$1" >/dev/null 2>&1; }

require_tools() {
	need_cmd curl || die "curl is required"
	for c in tar sha256sum systemctl; do
		need_cmd "$c" || die "$c is required"
	done
}

# ------------------------------------------------------------------ flags ---

# Spelled out rather than read back from $0, which is "sh" when the script
# arrives on stdin — the exact case --help most needs to work in.
usage() {
	cat <<-EOF
		Ozymandis installer.

		  curl -sSL https://kingzion24.github.io/ozymandis/install.sh | sudo sh

		Provisions K3s, Postgres, and Ozymandis as a systemd unit on Debian or
		Ubuntu. Safe to re-run: it replaces the binary and the unit and leaves
		every generated secret alone.

		Flags (when piped, pass them after 'sh -s --'):
		  --version vX.Y.Z    install a specific release rather than the latest
		  --binary PATH       install a binary you already have, no download
		  --port N            listen port, default 8080
		  --rotate-token      issue a new dashboard token instead of keeping it
		  --skip-k3s          use the kubeconfig already present
		  --database-url URL  use an existing Postgres instead of installing one
		  --help              print this and exit
	EOF
}

parse_flags() {
	while [ $# -gt 0 ]; do
		case "$1" in
			--version)      VERSION="${2:-}"; shift 2 ;;
			--binary)       BINARY="${2:-}"; shift 2 ;;
			--port)         PORT="${2:-}"; PORT_SET="yes"; shift 2 ;;
			--database-url) DATABASE_URL="${2:-}"; shift 2 ;;
			--rotate-token) ROTATE_TOKEN="yes"; shift ;;
			--skip-k3s)     SKIP_K3S="yes"; shift ;;
			--help|-h)      usage; exit 0 ;;
			*) die "unknown flag '$1'" ;;
		esac
	done
	case "$PORT" in
		''|*[!0-9]*) die "--port must be a number, got '$PORT'" ;;
	esac
	if [ -n "$BINARY" ]; then
		[ -f "$BINARY" ] || die "--binary '${BINARY}' is not a file"
		# Two sources for one binary is not a fallback chain, it is an
		# unanswered question about which one gets installed. Say so rather
		# than picking.
		if [ -n "$VERSION" ]; then
			die "--binary and --version name two different things to install — pass one"
		fi
	fi
}

# ----------------------------------------------------------------- secrets --

# env_get reads a value out of the existing environment file.
#
# Re-running the installer must never mint a new OZYMANDIS_SECRET_KEY: it seals
# every stored secret, and losing it loses them with no recovery path. Same for
# the database password, which is the only copy anybody has.
env_get() {
	[ -f "$ENV_FILE" ] || return 1
	v=$(sed -n "s/^$1=//p" "$ENV_FILE" | head -n1)
	[ -n "$v" ] || return 1
	printf '%s' "$v"
}

# env_put sets KEY=value in a file, replacing the line if the key is already
# there and appending it if not. Every other line passes through untouched.
#
# awk reading the pair from its environment rather than sed with the value
# spliced into a pattern: a database URL and a base64 key are full of the
# characters sed would read as syntax.
env_put() {
	ENV_K="$2" ENV_V="$3" awk '
		BEGIN { k = ENVIRON["ENV_K"]; v = ENVIRON["ENV_V"] }
		!done && index($0, k "=") == 1 { print k "=" v; done = 1; next }
		{ print }
		END { if (!done) print k "=" v }
	' "$1" > "$1.put"
	cat "$1.put" > "$1"
	rm -f "$1.put"
}

# env_default adds KEY=value only when the file has no value for it.
env_default() {
	if ! sed -n "s/^$2=//p" "$1" | grep -q .; then
		env_put "$1" "$2" "$3"
	fi
}

rand_hex() { od -An -tx1 -N"${1:-24}" /dev/urandom | tr -d ' \n'; }
rand_b64() { head -c "${1:-32}" /dev/urandom | base64 | tr -d '\n'; }

# ---------------------------------------------------------------- release ---

resolve_version() {
	[ -n "$VERSION" ] && return 0
	step "Resolving the latest release"
	VERSION=$(curl -fsSL "https://api.github.com/repos/${REPO}/releases/latest" \
		| sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' \
		| head -n1) || true
	[ -n "$VERSION" ] || die "could not resolve the latest release — pass --version vX.Y.Z"
	say "$VERSION"
}

install_binary() {
	step "Installing ozymandis ${VERSION} (${ARCH})"

	num="${VERSION#v}"
	tarball="ozymandis_${num}_linux_${ARCH}.tar.gz"
	base="https://github.com/${REPO}/releases/download/${VERSION}"

	tmp=$(mktemp -d)
	trap 'rm -rf "$tmp"' EXIT INT TERM

	curl -fsSL -o "${tmp}/${tarball}" "${base}/${tarball}" \
		|| die "download failed: ${base}/${tarball}"
	curl -fsSL -o "${tmp}/checksums.txt" "${base}/checksums.txt" \
		|| die "download failed: ${base}/checksums.txt"

	# Verified before it is unpacked, not after it is installed. A checksum
	# checked once the binary is already in place is a report, not a gate.
	want=$(sed -n "s/^\([0-9a-f]\{64\}\)[[:space:]]\{1,\}\*\{0,1\}${tarball}\$/\1/p" \
		"${tmp}/checksums.txt" | head -n1)
	[ -n "$want" ] || die "no checksum published for ${tarball}"
	got=$(sha256sum "${tmp}/${tarball}" | cut -d' ' -f1)
	[ "$want" = "$got" ] || die "checksum mismatch for ${tarball}: expected ${want}, got ${got}"
	say "checksum ok"

	tar -xzf "${tmp}/${tarball}" -C "$tmp" || die "could not unpack ${tarball}"
	[ -f "${tmp}/ozymandis" ] || die "${tarball} does not contain a ozymandis binary"

	install -m 0755 "${tmp}/ozymandis" "${INSTALL_DIR}/ozymandis.new"
	mv -f "${INSTALL_DIR}/ozymandis.new" "${INSTALL_DIR}/ozymandis"
	say "${INSTALL_DIR}/ozymandis"

	# The CLI, when the release carries one.
	#
	# Optional rather than required, so this script keeps working against a
	# release published before oz existed — an installer that dies on a missing
	# file turns an old tag into an uninstallable one. The server is what this
	# script is for; oz is a convenience beside it.
	if [ -f "${tmp}/oz" ]; then
		install -m 0755 "${tmp}/oz" "${INSTALL_DIR}/oz.new"
		mv -f "${INSTALL_DIR}/oz.new" "${INSTALL_DIR}/oz"
		say "${INSTALL_DIR}/oz"
	fi

	install_backup_files "$tmp"

	rm -rf "$tmp"
	trap - EXIT INT TERM
}

# install_backup_files puts the control plane's backup script and its timer in
# place, from a directory that holds them.
#
# Optional on the same terms as oz: a release from before they existed has
# none, and must still install.
install_backup_files() {
	for f in ozymandis-backup ozymandis-backup.service ozymandis-backup.timer; do
		[ -f "$1/$f" ] || return 0
	done
	install -m 0755 "$1/ozymandis-backup" "${INSTALL_DIR}/ozymandis-backup"
	install -m 0644 "$1/ozymandis-backup.service" "${UNIT_DIR}/ozymandis-backup.service"
	install -m 0644 "$1/ozymandis-backup.timer" "${UNIT_DIR}/ozymandis-backup.timer"
	BACKUPS="off"
	say "${INSTALL_DIR}/ozymandis-backup"
}

# install_local_binary puts a binary you already have in place, skipping the
# release download and everything that depends on one.
#
# What it exists for is the install that cannot use a release: a build from a
# working tree, or a first install before anything has been published.
#
# It does not verify a checksum, and that is not an omission. The download path
# compares what arrived over the network against what the publisher signed for;
# a file handed over on the command line has no such counterparty, and a
# checksum the operator computes over their own file proves only that the disk
# read it back correctly. What is worth checking here is different, and cheap:
# that the file could actually run on this machine. A binary for another
# architecture installs perfectly, starts, and dies — surfacing at wait_healthy
# as "ozymandis exited", which reads as the service being broken rather than as
# the wrong file having been handed over.
install_local_binary() {
	VERSION="${VERSION:-local}"
	step "Installing ozymandis from ${BINARY} (${ARCH})"

	[ "$(od -An -tx1 -N4 "$BINARY" | tr -d ' \n')" = "7f454c46" ] \
		|| die "${BINARY} is not an ELF binary"

	# e_machine, two bytes at offset 18, little-endian: 0x3e is x86-64,
	# 0xb7 is aarch64.
	case "${ARCH}:$(od -An -tx1 -j18 -N2 "$BINARY" | tr -d ' \n')" in
		amd64:3e00|arm64:b700) ;;
		*) die "${BINARY} is not built for ${ARCH} — build it with GOOS=linux GOARCH=${ARCH}" ;;
	esac

	install -m 0755 "$BINARY" "${INSTALL_DIR}/ozymandis.new"
	mv -f "${INSTALL_DIR}/ozymandis.new" "${INSTALL_DIR}/ozymandis"
	say "${INSTALL_DIR}/ozymandis"

	# oz beside it, on the same terms the release tarball offers it: present is
	# installed, absent is not an error. `make build` leaves both in the same
	# directory, so this is the ordinary case rather than a clever one.
	oz_src="$(dirname "$BINARY")/oz"
	if [ -f "$oz_src" ]; then
		install -m 0755 "$oz_src" "${INSTALL_DIR}/oz.new"
		mv -f "${INSTALL_DIR}/oz.new" "${INSTALL_DIR}/oz"
		say "${INSTALL_DIR}/oz"
	fi

	# Beside the binary, or where a working tree keeps them: bin/ozymandis is
	# built two levels from build/host.
	install_backup_files "$(dirname "$BINARY")"
	[ "$BACKUPS" = "off" ] || install_backup_files "$(dirname "$BINARY")/../build/host"
}

# -------------------------------------------------------------------- k3s ---

# k3s_args prints what K3s is installed with.
#
# --secrets-encryption only for a cluster that does not exist yet, or that has it
# already: without it K3s could no longer read the secrets of that one. On any
# other it is one step of a key change that K3s warns can corrupt the cluster when
# the steps are not followed, and that is not a script's to start on somebody's
# server. K3s being stopped does not make a cluster new, so what is asked is
# whether it has data.
#
# --disable traefik: see install_k3s.
k3s_args() {
	if [ -e "$K3S_DATA" ] && [ ! -e "$K3S_DATA/cred/encryption-config.json" ]; then
		echo "--disable traefik"
	else
		echo "--disable traefik --secrets-encryption"
	fi
}

# say_if_unencrypted points at the guide when the cluster stores secrets as they
# are. It never stops an install: the cluster worked before it.
say_if_unencrypted() {
	if k3s secrets-encrypt status 2>/dev/null | grep -q "Encryption Status: Disabled"; then
		warn "this cluster does not encrypt the secrets in its datastore."
		say  "to turn it on, see \"Encrypting secrets on an existing cluster\" in"
		say  "https://github.com/${REPO}/blob/manhattan/USER_GUIDE.md"
	fi
}

install_k3s() {
	if [ "$SKIP_K3S" = "yes" ]; then
		step "Skipping K3s (--skip-k3s)"
		[ -r "$K3S_KUBECONFIG" ] || die "--skip-k3s given but ${K3S_KUBECONFIG} is not readable"
		return 0
	fi

	if need_cmd k3s && systemctl is-active --quiet k3s; then
		step "K3s is already running"
		# Not reconfigured. If this cluster was installed with K3s's bundled
		# Traefik, it is still there and still holding :80 and :443 — see the
		# comment on the install below for why that matters.
		if k3s kubectl get deployment traefik -n kube-system >/dev/null 2>&1; then
			warn "this cluster runs K3s's bundled Traefik, which has no ACME resolver."
			say  "an ingress controller you install yourself will collide with it over"
			say  "ports 80 and 443. Remove it first:"
			say  "  k3s kubectl -n kube-system delete helmchart traefik"
		fi
		say_if_unencrypted
	else
		step "Installing K3s"
		# --disable traefik: this installer does not own the edge.
		#
		# Ozymandis annotates its Ingresses with the name of an ACME resolver the
		# operator configures on their own ingress controller. K3s's bundled
		# Traefik ships with no resolvers at all, so leaving it in place would
		# serve every hostname the controller's built-in self-signed certificate
		# while every deploy stayed green.
		#
		# Worse, it would still be holding the host's :80 and :443. A controller
		# installed afterwards asks for the same ports and never schedules —
		# which is a deadlock that reads as a broken cluster rather than as two
		# things competing for one edge. One place configures the edge, and it is
		# not this script.
		curl -sfL https://get.k3s.io \
			| INSTALL_K3S_SKIP_SELINUX_RPM=true INSTALL_K3S_EXEC="$(k3s_args)" sh - \
			|| die "K3s install failed"
	fi

	step "Waiting for the node to be ready"
	i=0
	while [ "$i" -lt 60 ]; do
		if k3s kubectl wait --for=condition=Ready node --all --timeout=10s >/dev/null 2>&1; then
			say "ready"
			return 0
		fi
		i=$((i + 1))
		sleep 5
	done
	die "the K3s node did not become ready — check \`journalctl -u k3s\`"
}

# --------------------------------------------------------------- postgres ---

# psql_as_postgres runs psql as the database superuser.
#
# `su -c` takes one string, so every argument is quoted here rather than at each
# call site. Done once, in one place: a value carrying a quote would otherwise
# close the string early and hand the rest to the shell as a command of its own.
psql_as_postgres() {
	cmd="psql"
	for a in "$@"; do
		cmd="${cmd} '$(printf '%s' "$a" | sed "s/'/'\\\\''/g")'"
	done
	su - postgres -c "$cmd"
}

# pg_answers reports whether a local Postgres server is running and reachable.
pg_answers() {
	need_cmd psql || return 1
	id -u postgres >/dev/null 2>&1 || return 1
	psql_as_postgres -tAc "SELECT 1" >/dev/null 2>&1
}

install_postgres() {
	if [ -n "$DATABASE_URL" ]; then
		step "Using the Postgres given on the command line"
		return 0
	fi

	# An existing DSN is reused verbatim. The role's password lives nowhere
	# else, so regenerating one would orphan the database the install is on.
	if existing=$(env_get OZYMANDIS_DATABASE_URL); then
		step "Keeping the existing database"
		DATABASE_URL="$existing"
		return 0
	fi

	step "Postgres"

	# Whether a server answers, not whether a client binary exists.
	#
	# psql is packaged separately from the server, so a box can carry the client
	# for a database that lives somewhere else entirely. Taking that as proof of
	# a local server installs nothing, and the install then fails at the first
	# connection — which reads as Ozymandis being broken rather than as Postgres
	# being absent.
	if pg_answers; then
		say "already installed and running"
	else
		say "installing"
		DEBIAN_FRONTEND=noninteractive apt-get update -qq
		DEBIAN_FRONTEND=noninteractive apt-get install -y -qq postgresql \
			|| die "could not install postgresql"
		# Outside the branch above rather than inside it, because a server that
		# is installed but stopped reaches here too, and that case needs
		# starting rather than installing.
		systemctl enable --now postgresql >/dev/null 2>&1 || true
		pg_answers || die "postgres is installed but not answering — check \`systemctl status postgresql\`"
	fi

	pw=$(rand_hex 24)
	role_exists=$(psql_as_postgres -tAc \
		"SELECT 1 FROM pg_roles WHERE rolname='${DB_ROLE}'" 2>/dev/null || true)
	if [ "$role_exists" = "1" ]; then
		psql_as_postgres -qc "ALTER ROLE \"${DB_ROLE}\" WITH LOGIN PASSWORD '${pw}'" >/dev/null \
			|| die "could not reset the ${DB_ROLE} role password"
	else
		psql_as_postgres -qc "CREATE ROLE \"${DB_ROLE}\" WITH LOGIN PASSWORD '${pw}'" >/dev/null \
			|| die "could not create the ${DB_ROLE} role"
	fi

	db_exists=$(psql_as_postgres -tAc \
		"SELECT 1 FROM pg_database WHERE datname='${DB_NAME}'" 2>/dev/null || true)
	if [ "$db_exists" = "1" ]; then
		say "database ${DB_NAME} already exists"
	else
		su - postgres -c "createdb -O \"${DB_ROLE}\" \"${DB_NAME}\"" \
			|| die "could not create the ${DB_NAME} database"
		say "database ${DB_NAME} created"
	fi

	DATABASE_URL="postgres://${DB_ROLE}:${pw}@127.0.0.1:5432/${DB_NAME}?sslmode=disable"
	say "database ready"
}

# ------------------------------------------------------------------ config --

configure() {
	step "Writing ${ENV_FILE}"

	id -u "$SVC_USER" >/dev/null 2>&1 || \
		useradd --system --no-create-home --shell /usr/sbin/nologin "$SVC_USER"

	mkdir -p "$CONF_DIR"
	chmod 0750 "$CONF_DIR"
	chown root:"$SVC_USER" "$CONF_DIR"

	# The k3s kubeconfig is root-only, and widening it would hand cluster-admin
	# to every local user. Copying gives the service its own 0600 copy instead.
	[ -r "$K3S_KUBECONFIG" ] || die "${K3S_KUBECONFIG} is not readable"
	install -o "$SVC_USER" -g "$SVC_USER" -m 0600 "$K3S_KUBECONFIG" "$KUBECONFIG_DST"

	umask 077
	if [ -f "$ENV_FILE" ]; then
		# An existing file is the operator's, not a template's. It is copied
		# whole and only completed: rewriting it from the handful of values
		# this script knows about used to drop every setting it did not — the
		# app domain among them, and an install that loses that retires each
		# app's hostname on its next deploy.
		cp "$ENV_FILE" "${ENV_FILE}.new"
		env_default "${ENV_FILE}.new" OZYMANDIS_DATABASE_URL "$DATABASE_URL"
		env_default "${ENV_FILE}.new" OZYMANDIS_KUBECONFIG "$KUBECONFIG_DST"
		env_default "${ENV_FILE}.new" OZYMANDIS_ADDR ":${PORT}"
		env_default "${ENV_FILE}.new" OZYMANDIS_SECRET_KEY "$(rand_b64 32)"
		env_default "${ENV_FILE}.new" OZYMANDIS_AUTH_TOKEN "$(rand_hex 24)"
		if [ "$PORT_SET" = "yes" ]; then
			env_put "${ENV_FILE}.new" OZYMANDIS_ADDR ":${PORT}"
		fi
		if [ "$ROTATE_TOKEN" = "yes" ]; then
			env_put "${ENV_FILE}.new" OZYMANDIS_AUTH_TOKEN "$(rand_hex 24)"
		fi
	else
		secret_key=$(rand_b64 32)
		auth_token=$(rand_hex 24)
		# Generated, never the binary's own fallback: a password every install
		# shares is one anybody can look up.
		SUPERUSER_NAME="admin"
		SUPERUSER_PASSWORD=$(rand_hex 12)
		FRESH_INSTALL="yes"
		cat > "${ENV_FILE}.new" <<-EOF
			# Written by the Ozymandis installer. Re-running leaves this file as it is
			# and only adds what is missing; edit freely and restart the service.
			#
			# OZYMANDIS_SECRET_KEY seals stored secrets. There is no recovery path if it
			# is lost, so back this file up before you need it.
			OZYMANDIS_DATABASE_URL=${DATABASE_URL}
			OZYMANDIS_KUBECONFIG=${KUBECONFIG_DST}
			OZYMANDIS_ADDR=:${PORT}
			OZYMANDIS_AUTH_TOKEN=${auth_token}
			OZYMANDIS_SECRET_KEY=${secret_key}

			# The administrator the first start creates. Read once: after that the
			# password lives in the database and is changed from the team page, so
			# editing it here does nothing.
			OZYMANDIS_SUPERUSER_NAME=${SUPERUSER_NAME}
			OZYMANDIS_SUPERUSER_PASSWORD=${SUPERUSER_PASSWORD}

			# The ACME resolver the ingress controller obtains certificates from — a
			# name from its own certificatesResolvers configuration, such as
			# "letsencrypt". Every hostname is then issued for individually.
			#
			# Written EMPTY on a fresh install, deliberately. This script installs K3s
			# with --disable traefik and installs no ingress controller of its own, so
			# on a fresh machine there is no controller here yet and no resolver name
			# that could be correct. Naming one that does not exist does not fail:
			# hostnames are served the controller's own certificate, browsers refuse
			# it, and nothing here or in the dashboard reports why. Empty serves plain
			# http instead — visibly wrong rather than invisibly wrong. Set this once
			# you have installed a controller, to the name of ITS resolver.
			OZYMANDIS_CERT_RESOLVER=

			# The zone the dashboard prints clock times in — log lines, cluster events,
			# request logs. An IANA name such as "Africa/Nairobi" or "Europe/Lisbon".
			#
			# Empty means the machine's own zone, which on a server installed from an
			# image is almost always UTC. That is not wrong so much as unreadable:
			# instants are stored in UTC and should be, but a log you are reading
			# because something broke half an hour ago is one you line up against the
			# clock on the wall, not against a three-hour subtraction.
			TZ=

			# The namespace your ingress controller runs in. Setting it is what turns
			# on network isolation: each app's namespace then accepts traffic only from
			# its own owner's namespaces and from the edge. Empty leaves every pod able
			# to reach every other tenant's pods directly, so set it as soon as the
			# controller from the closing notes is installed — "traefik", for instance.
			OZYMANDIS_INGRESS_NAMESPACE=

			# Set OZYMANDIS_BASE_URL to a public https URL to turn magic-link sign-in on,
			# and OZYMANDIS_APP_DOMAIN to the domain apps get a hostname under.
			#OZYMANDIS_BASE_URL=
			#OZYMANDIS_APP_DOMAIN=
		EOF
	fi
	chown root:"$SVC_USER" "${ENV_FILE}.new"
	chmod 0640 "${ENV_FILE}.new"
	mv -f "${ENV_FILE}.new" "$ENV_FILE"

	# The port the service will actually listen on, which on a re-run is the
	# one already in the file. The health check and the summary both use it.
	addr=$(env_get OZYMANDIS_ADDR || printf ':%s' "$PORT")
	PORT="${addr##*:}"

	say "configuration preserved across re-runs"
}

install_unit() {
	step "Installing the systemd unit"
	cat > "$UNIT_FILE" <<-EOF
		[Unit]
		Description=Ozymandis — a self-hosted PaaS for Kubernetes
		Documentation=https://github.com/${REPO}
		After=network-online.target postgresql.service k3s.service
		Wants=network-online.target

		[Service]
		Type=simple
		User=${SVC_USER}
		Group=${SVC_USER}
		EnvironmentFile=${ENV_FILE}
		ExecStart=${INSTALL_DIR}/ozymandis
		Restart=always
		RestartSec=5

		NoNewPrivileges=yes
		PrivateTmp=yes
		ProtectSystem=full
		ProtectHome=yes
		ProtectControlGroups=yes
		ProtectKernelTunables=yes
		RestrictSUIDSGID=yes

		[Install]
		WantedBy=multi-user.target
	EOF
	systemctl daemon-reload
	systemctl enable ozymandis >/dev/null 2>&1
	systemctl restart ozymandis
	say "ozymandis.service started"
}

# setup_backups turns the nightly control-plane backup on when its settings are
# there, and never writes those settings.
#
# Nothing in here can fail the install. A server with no backup is worse than
# one with, and better than one with half an Ozymandis on it.
setup_backups() {
	[ "$BACKUPS" = "missing" ] && return 0
	step "Control plane backups"

	if ! need_cmd restic; then
		DEBIAN_FRONTEND=noninteractive apt-get install -y -qq restic >/dev/null 2>&1 \
			|| warn "could not install restic — backups need it: apt-get install restic"
	fi
	need_cmd pg_dump \
		|| warn "pg_dump is not installed — backups need it: apt-get install postgresql-client"

	if [ ! -f "$BACKUP_ENV" ]; then
		say "off — ${BACKUP_ENV} does not exist"
		return 0
	fi
	if systemctl enable --now ozymandis-backup.timer >/dev/null 2>&1; then
		BACKUPS="on"
		say "on, every night"
	else
		warn "could not enable ozymandis-backup.timer"
	fi
}

# ------------------------------------------------------------------ verify ---

wait_healthy() {
	step "Waiting for the dashboard"
	i=0
	while [ "$i" -lt 60 ]; do
		code=$(curl -fsS -o /dev/null -w '%{http_code}' \
			"http://127.0.0.1:${PORT}/healthz" 2>/dev/null || printf '000')
		if [ "$code" = "200" ]; then
			say "healthy"
			return 0
		fi
		# 503 is the documented answer when the process is up but the cluster is
		# not reachable yet, so it is worth continuing to wait on.
		if ! systemctl is-active --quiet ozymandis; then
			printf '\n'
			journalctl -u ozymandis -n 40 --no-pager >&2 || true
			die "ozymandis exited — see the log above"
		fi
		i=$((i + 1))
		sleep 2
	done
	printf '\n'
	journalctl -u ozymandis -n 40 --no-pager >&2 || true
	die "the dashboard did not become healthy within 2 minutes"
}

public_addr() {
	ip=$(curl -fsS --max-time 5 https://api.ipify.org 2>/dev/null || true)
	[ -n "$ip" ] || ip=$(hostname -I 2>/dev/null | awk '{print $1}')
	[ -n "$ip" ] || ip="<server-ip>"
	printf '%s' "$ip"
}

summary() {
	addr=$(public_addr)
	cat <<-EOF

		  Ozymandis ${VERSION} is running.

		    URL       http://${addr}:${PORT}
	EOF
	if [ "$FRESH_INSTALL" = "yes" ]; then
		cat <<-EOF
		    Username  ${SUPERUSER_NAME}
		    Password  ${SUPERUSER_PASSWORD}

		  Sign in with these, then change the password on the team page. It is
		  shown once here and kept in ${ENV_FILE}.
		EOF
	else
		cat <<-EOF

		  Sign in as you did before: accounts and passwords live in the
		  database and were not touched.
		EOF
	fi
	cat <<-EOF

		    Config    ${ENV_FILE}
		    Service   systemctl status ozymandis
		    Logs      journalctl -u ozymandis -f

		  This dashboard is served over plain HTTP, so the password crosses the
		  network in the clear. Put it behind a domain and TLS before you rely
		  on it, or reach it over an SSH tunnel in the meantime:

		    ssh -L ${PORT}:127.0.0.1:${PORT} root@${addr}

		  THIS INSTALLER DOES NOT SET UP TLS, and there is no ingress controller
		  on this cluster — K3s was installed with --disable traefik. Apps you
		  deploy are reachable over plain http and nothing will report that as a
		  fault. The edge is yours to wire, in one place, deliberately:

		    1. Install an ingress controller with an ACME resolver. Traefik with
		       a Let's Encrypt resolver over TLS-ALPN-01 is what this is built
		       against.
		    2. Set OZYMANDIS_CERT_RESOLVER in ${ENV_FILE} to that resolver's
		       name, and OZYMANDIS_INGRESS_NAMESPACE to the namespace the
		       controller runs in, then: systemctl restart ozymandis

		  Until OZYMANDIS_INGRESS_NAMESPACE is set, apps are not network-isolated
		  from each other: any pod can reach any other app's pods directly.

		  Leave OZYMANDIS_CERT_RESOLVER empty until step 1 is done. A name that
		  matches no resolver is not an error anywhere — hostnames are served the
		  controller's own certificate and every deploy still goes green. See the
		  Certificates section of the README.

		  Back up ${ENV_FILE}. OZYMANDIS_SECRET_KEY seals your stored secrets and
		  cannot be regenerated.

	EOF
	case "$BACKUPS" in
		on) cat <<-EOF
			  BACKUPS OF THE CONTROL PLANE ARE ON, every night. They do not contain
			  OZYMANDIS_SECRET_KEY: without your own copy of it they are of no use.

		EOF
		;;
		off) cat <<-EOF
			  BACKUPS OF THE CONTROL PLANE ARE OFF. If this server is lost, so is the
			  record of every app, domain and secret. To turn them on, write
			  ${BACKUP_ENV} as "Backing up the control plane" in the user guide
			  describes, then:

			    chmod 0600 ${BACKUP_ENV}
			    ozymandis-backup run
			    systemctl enable --now ozymandis-backup.timer

		EOF
		;;
	esac
}

# -------------------------------------------------------------------- main ---

main() {
	parse_flags "$@"
	require_root
	require_platform
	require_tools

	printf '\n\033[1mOzymandis installer\033[0m — %s/%s\n' "$(uname -s)" "$ARCH"

	if [ -n "$BINARY" ]; then
		install_local_binary
	else
		resolve_version
		install_binary
	fi
	install_k3s
	install_postgres
	configure
	install_unit
	setup_backups
	wait_healthy
	summary
}

# Called on the last line so a truncated download runs nothing. Everything
# above is a definition; a connection that drops midway leaves a shell that has
# learned some functions and provisioned no part of a machine.
main "$@"
