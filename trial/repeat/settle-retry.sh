# Repeats the one pg-boss test that failed on ARM64, against the same three servers as pg-boss.sh.
# Run it inside gobag run. Usage: settle-retry.sh <attempts>
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
. "$here/pg-boss-sides.sh"
for lane in $(seq $lanes); do
  for attempt in $(seq "$lane" $lanes "$1"); do
    for side in $sides; do
      IFS=: read -r name host port <<< "$side"
      POSTGRES_HOST=$host POSTGRES_PORT=$port bash "$here/once.sh" "$name" "$attempt" 'expected 3 to be 2' "../lane$lane" \
        node_modules/.bin/vitest run --typecheck.enabled=false test/settleRetryTest.ts -t 'loses a deadlock'
    done
  done &
done
wait
bash "$here/summary.sh"
