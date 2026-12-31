#!/bin/sh
# Everything is written under /tmp, the one place an app may write.
set -eu

# A server that takes a while to listen, which most real ones do. What reaches
# the new pod before then is what a missing readiness check loses.
sleep "${START_DELAY:-0}"

cat >/tmp/nginx.conf <<EOF
pid /tmp/nginx.pid;
events {}
http {
  access_log off;
  client_body_temp_path /tmp/b; proxy_temp_path /tmp/p;
  fastcgi_temp_path /tmp/f; uwsgi_temp_path /tmp/u; scgi_temp_path /tmp/s;
  server { listen 8080; location / { return 200 "${GREETING:-hello}\n"; } }
}
EOF
exec nginx -c /tmp/nginx.conf -g 'daemon off;'
