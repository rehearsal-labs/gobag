#!/usr/bin/env bash
# Installs the packed archives from dist/ into an empty folder without the npm registry and runs
# Gobag from there, as a user of the published packages would.
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
cd "$root"
version=$(node -p 'require("./package.json").version')
platform=$(node -p 'process.platform + "-" + process.arch')
scratch=$(mktemp -d)
trap 'rm -rf "$scratch"' EXIT
export npm_config_cache="$scratch/cache" npm_config_offline=true npm_config_update_notifier=false TMPDIR="$scratch"

# The other platforms' packages are not on disk; npm skips them because they are optional.
npm install --prefix "$scratch/project" --no-audit --no-fund \
  "$root/dist/gobag-$version.tgz" "$root/dist/rehearsal-labs-gobag-$platform-$version.tgz"
gobag=$scratch/project/node_modules/.bin/gobag

test "$("$gobag" --version)" = "gobag $version"
"$gobag" demo

status=0
"$gobag" run -- sh -c 'exit 3' || status=$?
test "$status" = 3

# A SIGTERM to the launcher reaches the command, and Gobag still stops everything.
"$gobag" run -- sh -c 'touch "$1"; exec sleep 60' sh "$scratch/started" &
launcher=$!
tries=0
until [ -e "$scratch/started" ]; do
  tries=$((tries + 1))
  if [ "$tries" -gt 600 ] || ! kill -0 "$launcher" 2>/dev/null; then
    echo "The command did not start under gobag run." >&2
    exit 1
  fi
  sleep 0.1
done
kill -TERM "$launcher"
status=0
wait "$launcher" || status=$?
test "$status" = 143
test -z "$(find "$scratch" -maxdepth 1 -name 'gobag-*')"
echo "The packed archives install offline and run."
