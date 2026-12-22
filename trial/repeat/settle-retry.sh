# Repeats the one pg-boss test that failed on ARM64 and times the race it depends on, then lists the
# settings in which Gobag's Postgres and the image differ. Run it inside gobag run. Usage:
# settle-retry.sh <attempts>
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
. "$here/pg-boss-sides.sh"
for lane in $(seq $lanes); do
  for attempt in $(seq "$lane" $lanes "$1"); do
    for side in $sides; do
      IFS=: read -r name host port <<< "$side"
      MARGIN_FILE="$OUT/race-$name.txt" NODE_OPTIONS="--require=$here/race.cjs" POSTGRES_HOST=$host POSTGRES_PORT=$port bash "$here/once.sh" "$name" "$attempt" 'expected 3 to be 2' "../lane$lane" \
        node_modules/.bin/vitest run --typecheck.enabled=false test/settleRetryTest.ts -t 'loses a deadlock'
    done
  done &
done
wait
bash "$here/summary.sh"
{
  echo '| side | repeats timed | fetch saw one job | median fetch, ms | median insert, ms | median new connection, ms |'
  echo '| --- | --- | --- | --- | --- | --- |'
  for file in "$OUT"/race-*.txt; do
    middle() { cut -d' ' -f"$1" "$file" | sort -n | awk '{ a[NR] = $1 } END { print a[int((NR + 1) / 2)] }'; }
    echo "| $(basename "$file" .txt | sed s/race-//) | $(wc -l < "$file") | $(grep -c ' 1$' "$file" || true) | $(middle 1) | $(middle 2) | $(middle 3) |"
  done
} | tee -a "$GITHUB_STEP_SUMMARY"
settings() { psql "$1" -Atc "SELECT name || ' = ' || setting FROM pg_settings ORDER BY 1" -c 'SELECT version()'; }
diff <(settings "$DATABASE_URL") <(settings postgres://postgres:postgres@127.0.0.1:5434/postgres) | grep '^[<>]' | tee "$OUT/settings.txt" || true
