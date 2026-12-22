# Runs a command while gobag up holds the usual ports, then stops Gobag.
set -euo pipefail
log=$(mktemp)
gobag up > "$log" 2>&1 &
gobag=$!
tries=0
until grep -q 'Ctrl-C' "$log"; do
  tries=$((tries + 1))
  if [ "$tries" -gt 600 ] || ! kill -0 "$gobag" 2>/dev/null; then cat "$log"; exit 1; fi
  sleep 0.1
done
cat "$log"
# The suites reach the services at their usual ports, so Gobag must have taken those.
for port in 5432 6379 9000 9092; do grep -q ":$port" "$log"; done
status=0
"$@" || status=$?
kill -TERM "$gobag"
wait "$gobag" || true
exit "$status"
