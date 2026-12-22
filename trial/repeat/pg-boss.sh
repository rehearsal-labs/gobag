# Repeats pg-boss's LISTEN/NOTIFY test file against Gobag's Postgres and against Docker, on one
# machine. Run it inside gobag run. Usage: pg-boss.sh <attempts of the test> <attempts of the file>
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
echo "$(nproc) processors" | tee -a "$GITHUB_STEP_SUMMARY"
password=postgres
docker run -d --name default -e POSTGRES_PASSWORD=$password postgres:18 > /dev/null
# The same image with the three durability settings that Gobag turns off.
docker run -d --name relaxed -e POSTGRES_PASSWORD=$password postgres:18 -c fsync=off -c synchronous_commit=off -c full_page_writes=off > /dev/null
address() { docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$1"; }
# The project's CI reaches Postgres on the Docker network too, not through a published port.
sides="gobag:127.0.0.1:$(node -p 'new URL(process.env.DATABASE_URL).port') docker:$(address default):5432 docker-durability-off:$(address relaxed):5432"
lanes=6
for side in $sides; do
  IFS=: read -r name host port <<< "$side"
  until PGPASSWORD=$password psql -h "$host" -p "$port" -U postgres -c 'SELECT 1' > /dev/null 2>&1; do sleep 0.5; done
  for lane in $(seq $lanes); do PGPASSWORD=$password psql -q -h "$host" -p "$port" -U postgres -c "CREATE DATABASE pgboss$lane"; done
done
# Each lane has its own database, whose name the project reads from this file only.
for lane in $(seq $lanes); do
  cp -al . "../lane$lane"
  sed "s/\"pgboss\"/\"pgboss$lane\"/" test/config.json > config.tmp && rm "../lane$lane/test/config.json" && mv config.tmp "../lane$lane/test/config.json"
done
vitest="node_modules/.bin/vitest run --typecheck.enabled=false test/listenNotifyTest.ts"
# The one test alone, sides in turns, with the time left before each heartbeat would be given up.
for attempt in $(seq "$1"); do
  for side in $sides; do
    IFS=: read -r name host port <<< "$side"
    MARGIN_FILE="$OUT/margins-$name.txt" NODE_OPTIONS="--require=$here/margin.cjs" POSTGRES_HOST=$host POSTGRES_PORT=$port \
      bash "$here/once.sh" "one-test.$name" "$attempt" 'heartbeat timed out' ../lane1 $vitest -t 'beyond the backstop'
  done
done
# The whole file, several at once as in the full suite, one side after the other.
for side in $sides; do
  IFS=: read -r name host port <<< "$side"
  for lane in $(seq $lanes); do
    for attempt in $(seq "$lane" $lanes "$2"); do
      POSTGRES_HOST=$host POSTGRES_PORT=$port bash "$here/once.sh" "whole-file.$name" "$attempt" 'heartbeat timed out' "../lane$lane" $vitest
    done &
  done
  wait
done
bash "$here/summary.sh"
{
  echo '| side | heartbeats | lost to the clock | median margin, ms | median heartbeat, ms | median clock update, ms |'
  echo '| --- | --- | --- | --- | --- | --- |'
  for file in "$OUT"/margins-*.txt; do
    middle() { cut -d' ' -f"$1" "$file" | sort -n | awk '{ a[NR] = $1 } END { print a[int((NR + 1) / 2)] }'; }
    echo "| $(basename "$file" .txt | sed s/margins-//) | $(wc -l < "$file") | $(grep -c '^-' "$file" || true) | $(middle 1) | $(middle 2) | $(middle 3) |"
  done
} | tee -a "$GITHUB_STEP_SUMMARY"
