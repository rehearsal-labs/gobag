# Installs the named projects side by side, then runs their own test commands under Gobag one after
# the other and reports each.
# Usage: suites.sh <name>...
set -uo pipefail
here=$(cd "$(dirname "$0")" && pwd)
failed=0
echo '| project | how | exit code | seconds | counts | servers left |' >> "$GITHUB_STEP_SUMMARY"
echo '| --- | --- | --- | --- | --- | --- |' >> "$GITHUB_STEP_SUMMARY"
# The commits are those of the earlier runs on Linux x64, so only the platform differs.
settings() {
  how=run
  case $1 in
    graphile-worker) source="graphile/worker 14b31469629e40d0071f1fa125a887cdb000af8c" ;;
    pg-boss) source="timgit/pg-boss 6d6e49e54470d79cdcad552fc68b75478821dd02" ;;
    node-pg-migrate) source="salsita/node-pg-migrate 9dccf3cca6289b0f545232ae09ada7d92a661189" ;;
    river) source="riverqueue/river 8c5872cab9e69f7832eac75f58e87ec551a51cd6" ;;
    bullmq) source="taskforcesh/bullmq 092c3422fcd818fb48c0ddc348170687edd09b78" how=up ;;
    asynq) source="hibiken/asynq b40eda466caf5df82a2a1f89a35fdb4541c92e90" how=up ;;
  esac
}
for name in "$@"; do
  settings "$name"
  # shellcheck disable=SC2086
  { bash "$here/fetch.sh" $source "$name" && (cd "$name" && bash "$here/$name.install.sh") && touch "$name.installed"; } > "$OUT/$name.install.log" 2>&1 &
done
wait
for name in "$@"; do
  settings "$name"
  log="$OUT/$name.log"
  echo "::group::$name"
  status=0
  [ -e "$name.installed" ] || status=install
  started=$(date +%s)
  if [ "$status" = 0 ]; then
    # Verbose Go output names each test, so they can be counted.
    if [ "$how" = up ]; then command=(bash "$here/with-up.sh"); else command=(gobag run --); fi
    (cd "$name" && GOFLAGS=-v "${command[@]}" bash "$here/$name.test.sh") > "$log" 2>&1 || status=$?
  else
    tail -20 "$OUT/$name.install.log"
  fi
  seconds=$(($(date +%s) - started))
  clean() { sed $'s/\033\\[[0-9;]*m//g' "$log" 2>/dev/null; }
  counts=$(clean | grep -E '^ *(Tests:|Tests  |Test Files|Test Suites:)' | tr -s ' ' | paste -sd ';' -)
  case $name in
    river | asynq) counts="$(clean | grep -cE '^ *--- PASS') passed, $(clean | grep -cE '^ *--- FAIL') failed, $(clean | grep -cE '^ *--- SKIP') skipped" ;;
    node-pg-migrate) counts="$(clean | grep -cE '^Migrations complete') complete runs" ;;
  esac
  [ "$status" = 0 ] || { failed=1; clean | grep -E 'FAIL|✕|●|Error' | head -20; }
  left=$(ps -eo args | grep -E 'gobag-(run|new)-' | grep -vc grep)
  echo "| $name | gobag $how | $status | $seconds | $counts | $left |" | tee -a "$GITHUB_STEP_SUMMARY"
  echo '::endgroup::'
done
exit "$failed"
