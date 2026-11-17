#!/usr/bin/env bash
# Launch ArcadeDB locally for the ACE `-backend arcade` path.
#
# ArcadeDB's server needs Java 21+ (the bundle is compiled to class 65). It does
# NOT start inside the Claude Code sandbox (Chromium-seccomp kills the async HTTP
# server), so run this in a normal terminal / on the deploy host.
#
#   ./scripts/run-arcadedb.sh
# then in another shell:
#   go run ./cmd/migrate -backend arcade
#   go run ./cmd/ace     -backend arcade
set -euo pipefail

HERE="$(cd "$(dirname "$0")/.." && pwd)"
ARCADE="${ARCADE_HOME:-$HERE/arcadedb-26.9.1}"
PASS="${ARCADE_ROOT_PASSWORD:-ace_admin_2026}"

# pick a Java >= 21
JH="${JAVA_HOME:-}"
if [ -z "$JH" ] || ! "$JH/bin/java" -version 2>&1 | grep -qE '"(2[1-9]|[3-9][0-9])'; then
  for c in /usr/lib/jvm/java-25-openjdk-amd64 /usr/lib/jvm/java-21-openjdk-amd64 \
           /usr/lib/jvm/java-1.25.0-openjdk-amd64; do
    [ -x "$c/bin/java" ] && JH="$c" && break
  done
fi
[ -n "$JH" ] || { echo "need Java 21+ (set JAVA_HOME)"; exit 1; }
echo "Java: $("$JH/bin/java" -version 2>&1 | head -1)"
echo "ArcadeDB: $ARCADE  (HTTP :2480, root password set)"

exec env JAVA_HOME="$JH" ARCADEDB_OPTS_MEMORY="-Xms128M -Xmx1G" \
  "$ARCADE/bin/server.sh" -Darcadedb.server.rootPassword="$PASS"
