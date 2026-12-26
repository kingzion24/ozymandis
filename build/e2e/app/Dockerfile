# The app the end-to-end tests deploy: nginx answering every request with
# $GREETING, plus a Postgres client so that one app can use another's database.
FROM nginxinc/nginx-unprivileged:1.27-alpine@sha256:65e3e85dbaed8ba248841d9d58a899b6197106c23cb0ff1a132b7bfe0547e4c0
USER 0
RUN apk add --no-cache postgresql16-client
COPY start.sh /start.sh
USER 101
EXPOSE 8080
ENTRYPOINT ["/bin/sh", "/start.sh"]
