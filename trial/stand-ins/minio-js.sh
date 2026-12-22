# Runs minio-js's functional tests against $SERVER_ENDPOINT, each group in its own process with a time
# limit, because the project lets one step wait for its answer for 30 minutes.
here=$(cd "$(dirname "$0")" && pwd)
cd minio-js && mkdir -p "$OUT/minio-js-$SIDE"
grep -oP "^  describe\('\K[^']+" tests/functional/functional-tests.js | nl -w1 -s' ' > groups.txt
one() {
  ENABLE_HTTPS=0 timeout 60 node_modules/.bin/mocha tests/functional/functional-tests.js --reporter json-stream \
    --fgrep "functional tests ${1#* } " > "$OUT/minio-js-$SIDE/${1%% *}.log" 2>&1
  [ $? != 124 ] || echo "[\"hung\",{\"fullTitle\":\"functional tests ${1#* } (stopped after 60 s)\"}]" >> "$OUT/minio-js-$SIDE/${1%% *}.log"
}
export -f one
xargs -d '\n' -P 4 -I{} bash -c 'one "$1"' _ {} < groups.txt
node "$here/mocha-results.mjs" "$OUT/minio-js-$SIDE"
