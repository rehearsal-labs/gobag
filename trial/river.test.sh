# The project reads three addresses on one server, as its own CI sets them.
set -euo pipefail
base=${DATABASE_URL%/postgres?sslmode=disable}
psql "$DATABASE_URL" -c 'CREATE DATABASE river_test' -c 'CREATE DATABASE river_dev'
export ADMIN_DATABASE_URL=$base
export DATABASE_URL="$base/river_dev?sslmode=disable"
export TEST_DATABASE_URL="$base/river_test?pool_max_conns=15&sslmode=disable"
make test TEST_DATABASE=postgres
