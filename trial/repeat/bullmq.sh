# Repeats BullMQ's metrics test against Gobag's Valkey and against Docker, taking the sides in turns
# on one machine. Run it inside gobag run. Usage: bullmq.sh <attempts> <attempts with a trace>
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
gobag=$(node -p 'new URL(process.env.REDIS_URL).port')
addresses=$(node -e 'require("node:dns").lookup("localhost", { all: true }, (e, all) => console.log(all.map(a => a.address).join(", ")))')
echo "$(nproc) processors; localhost is $addresses" | tee -a "$GITHUB_STEP_SUMMARY"
docker run -d -p 6380:6379 redis:7-alpine > /dev/null           # as the project's own CI starts it
docker run -d -p 6381:6379 valkey/valkey:9-alpine > /dev/null   # the engine Gobag ships
docker run -d -p 127.0.0.1:6382:6379 redis:7-alpine > /dev/null # published on IPv4 only, where Gobag listens
sleep 3
sides="gobag:localhost:$gobag gobag-by-ipv4-address:127.0.0.1:$gobag docker-redis7:localhost:6380 docker-valkey9:localhost:6381 docker-redis7-ipv4-only:localhost:6382"
every_side() { # attempt, ending of the side's name, options for node
  for side in $sides; do
    IFS=: read -r name host port <<< "$side"
    REDIS_HOST=$host REDIS_PORT=$port NODE_OPTIONS=$3 bash "$here/once.sh" "$name$2" "$1" 'write EPIPE' . \
      node_modules/.bin/vitest run --no-file-parallelism tests/metrics.test.ts
  done
}
lanes=$(($(nproc) / 2))
for lane in $(seq $lanes); do
  {
    for attempt in $(seq "$lane" $lanes "$1"); do every_side "$attempt" '' ''; done
    # The trace slows the client a little, so these attempts are counted apart.
    for attempt in $(seq "$lane" $lanes "$2"); do every_side "$attempt" +trace "--require=$here/trace.cjs"; done
  } &
done
wait
bash "$here/summary.sh"
