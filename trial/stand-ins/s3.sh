# Runs three projects' S3 tests against Gobag's stand-in and then against MinIO, a full S3 server, so
# a failure that both share is not counted against Gobag. Run it inside gobag run.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
work=$PWD
bash "$here/../fetch.sh" ceph/s3-tests 5b3987116eca0b4b8fa57d6b10f3db57bab196b6 s3-tests
bash "$here/../fetch.sh" minio/minio-js 1e50a93dbfb9a619f5c095fb42851e83fa7e0556 minio-js
bash "$here/../fetch.sh" minio/minio-go 6904dd698df591573b5d2e2817ac445fe188b9d9 minio-go
(cd minio-js && npm install --ignore-scripts --no-audit --no-fund > /dev/null 2>&1) &
(python3 -m venv venv && venv/bin/pip -q install -r s3-tests/requirements.txt pytest-xdist pytest-timeout) &
# MinIO publishes no images any more, so its last public source is built.
GOTOOLCHAIN=go1.24.8 GOBIN=$work go install github.com/minio/minio@v0.0.0-20260212201848-7aac2a2c5b7c > minio-build.log 2>&1 || { tail -5 minio-build.log; exit 1; }
wait
export ACCESS_KEY=trialaccess SECRET_KEY=trialsecretkey
MINIO_ROOT_USER=$ACCESS_KEY MINIO_ROOT_PASSWORD=$SECRET_KEY MINIO_KMS_SECRET_KEY=trial-key:$(head -c 32 /dev/zero | base64) \
  ./minio server --address 127.0.0.1:9100 "$work/minio-data" > minio.log 2>&1 &
until curl -sf http://127.0.0.1:9100/minio/health/live; do sleep 0.5; done
# Left out: what AWS itself does not do, and what needs Ceph's own timers, second clouds or accounts.
scope='not fails_on_aws and not bucket_logging and not bucket_logging_cleanup and not lifecycle_expiration and not lifecycle_transition and not cloud_transition and not cloud_restore and not iam_user and not iam_account and not s3website'
for side in "gobag ${AWS_ENDPOINT_URL_S3#http://}" 'minio 127.0.0.1:9100'; do
  export SIDE=${side% *} SERVER_ENDPOINT=${side#* }
  # One user for every role, since the stand-in checks no credentials.
  sed -e "s/^host = .*/host = ${SERVER_ENDPOINT%:*}/" -e "s/^port = .*/port = ${SERVER_ENDPOINT#*:}/" \
    -e "s/^access_key = .*/access_key = $ACCESS_KEY/" -e "s/^secret_key = .*/secret_key = $SECRET_KEY/" s3-tests/s3tests.conf.SAMPLE > "$SIDE.conf"
  (cd s3-tests && S3TEST_CONF="$work/$SIDE.conf" PYTHONPATH="$here" timeout 480 ../venv/bin/python -m pytest -p s3_areas -q -n 4 --timeout 40 \
    -m "$scope" s3tests/functional/test_s3.py s3tests/functional/test_headers.py > "$OUT/s3-tests-$SIDE.log" 2>&1) || tail -1 "$OUT/s3-tests-$SIDE.log"
  (cd minio-js && ENABLE_HTTPS=0 timeout 240 node_modules/.bin/mocha tests/functional/functional-tests.js \
    --reporter json --reporter-option "output=$OUT/minio-js-$SIDE.json" > "$OUT/minio-js-$SIDE.log" 2>&1) || true
  node "$here/mocha-results.mjs" "$OUT/minio-js-$SIDE.json" || echo "minio-js on $SIDE did not finish"
  bash "$here/minio-go.sh" minio-go > "$OUT/minio-go-$SIDE.build.log" 2>&1 || tail -5 "$OUT/minio-go-$SIDE.build.log"
done
bash "$here/table.sh"
