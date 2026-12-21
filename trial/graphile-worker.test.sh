# The project reads the Postgres settings of libpq, as its own CI sets them.
set -euo pipefail
export PGHOST=127.0.0.1 PGUSER=postgres PGPASSWORD=postgres
export PGPORT=$(node -p 'new URL(process.env.DATABASE_URL).port')
unset DATABASE_URL
createdb graphile_worker_test
yarn test:setupdb
yarn test:only --ci
