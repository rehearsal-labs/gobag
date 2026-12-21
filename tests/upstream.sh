#!/usr/bin/env bash
# Run unmodified upstream integration tests against the installed native bundle.
set -euo pipefail
gobag=${1:?Pass the absolute path to the installed gobag}
run_suite() (
  module=$1
  expected=$2
  pattern=$3
  info=$(go mod download -json "$module")
  test "$(jq -r .Sum <<<"$info")" = "$expected"
  cd "$(jq -er .Dir <<<"$info")"
  echo "Running $module"
  "$gobag" run -- bash -euc '
    case "$1" in
      github.com/jackc/pgx/*) export PGX_TEST_DATABASE="$DATABASE_URL" ;;
      github.com/lib/pq@*)
        port=${DATABASE_URL#postgres://postgres@127.0.0.1:}
        export PGPORT=${port%%/*} PGUSER=postgres PGDATABASE=postgres PGHOST=127.0.0.1 PGSSLMODE=disable
        [[ "$PGPORT" =~ ^[0-9]+$ ]] ;;
      github.com/hibiken/asynq@*)
        [[ "$REDIS_URL" =~ ^redis://127\.0\.0\.1:[0-9]+$ ]]
        set -- "$1" "$2" -redis_addr="${REDIS_URL#redis://}" ;;
    esac
    exec go test -mod=readonly -timeout 90s -count=1 -v -run "$2" . "${@:3}"
  ' upstream "$module" "$pattern" | tee "$scratch/results"
  grep -q '^--- PASS: Test' "$scratch/results"
  ! grep -q '^--- SKIP:' "$scratch/results" || exit 1
)
scratch=$(mktemp -d)
trap 'rm -rf "$scratch"' EXIT
run_suite github.com/jackc/pgx/v5@v5.13.0 'h1:Hl08k64maU0nrRyVUEbwCnK6/gT0EhMrtAqBHz9/gA4=' \
  '^Test(TransactionSuccessfulCommit|TransactionSuccessfulRollback|TxNestedTransactionCommit|TxNestedTransactionRollback|ConnSendBatch|ConnSendBatchCursorFetch|CopyFromFunc)$'
run_suite github.com/lib/pq@v1.12.3 'h1:tTWxr2YLKwIvK90ZXEw8GP7UFHtcbTtty8zsI+YjrfQ=' \
  '^Test(CopyInNull|CopyInMultipleValues|CopyInTypes|CopyInRaiseStmtTrigger|ListenerConnListen|ListenerConnUnlisten|ListenerNotifyExtra)$'
run_suite github.com/hibiken/asynq@v0.26.0 'h1:1Zxr92MlDnb1Zt/QR5g2vSCqUS03i95lUfqx5X7/wrw=' \
  '^TestClientEnqueue(WithGroupOption|WithTaskIDOption|WithConflictingTaskID|Unique|WithHeaders)?$'
