# What the backup script runs on: the Debian that install.sh supports, with the
# packages it installs. Used by `make test-control-plane-backup` only.
FROM debian:12-slim
RUN apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq \
	--no-install-recommends postgresql restic curl ca-certificates procps shellcheck >/dev/null
COPY ozymandis-backup /usr/local/bin/ozymandis-backup
COPY test-backup.sh /test-backup.sh
CMD ["/bin/sh", "/test-backup.sh"]
