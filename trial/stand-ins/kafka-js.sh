# Only the folders whose tests talk to a broker. The tests of TLS and SASL need listeners that
# neither side has, so they fail on both and are not counted against Gobag.
here=$(cd "$(dirname "$0")" && pwd)
cd kafkajs && KAFKA_VERSION=2.4 NODE_ENV=test KAFKAJS_DEBUG_PROTOCOL_BUFFERS=1 timeout 480 node_modules/.bin/jest \
  --ci --maxWorkers=4 --no-watchman --forceExit --reporters="$here/jest-reporter.cjs" \
  --testPathPattern 'src/(admin|broker|cluster|consumer|producer)/' > "$OUT/kafkajs-$SIDE.log" 2>&1 || echo "kafkajs on $SIDE ended with $?"
