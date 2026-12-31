#!/bin/sh
# What ozymandis-deploy refuses, and what it passes on. Needs no root, no server.
set -u
cd "$(dirname "$0")" || exit 1
T=$(mktemp -d); trap 'rm -rf "$T"' EXIT; FAILED=0
printf '#!/bin/sh\necho "args:$*"\necho "secret:${LEAK:-none}"\n' > "$T/upgrade.sh"
OZYMANDIS_UPGRADE="$T/upgrade.sh"; LEAK=yes; export OZYMANDIS_UPGRADE LEAK
no() {
	what="$1"; shift
	if out=$(./ozymandis-deploy "$@" 2>/dev/null); then echo "  FAIL accepted $what: $out"; FAILED=1; else echo "  ok   refused $what"; fi
}
no "no argument"
no "two arguments" v1.2.3 v1.2.4
no "an option after the version" v1.2.3 --help
no "a second command" 'v1.2.3; id'
no "--help" --help
no "two numbers" v1.2
no "an empty string" ''
no "a second line" "v1.2.3
--version"
no "a second version on a second line" "v1.2.3
v1.2.4"
no "a trailing dot" v1.2.3.
no "no v" 1.2.3
out=$(./ozymandis-deploy v1.22.3)
[ "$out" = "args:--version v1.22.3
secret:none" ] && echo "  ok   passes on the version and nothing else" || { echo "  FAIL $out"; FAILED=1; }
exit $FAILED
