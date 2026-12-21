# The project reads DATABASE_URL, so Gobag's value is used as it is.
set -euo pipefail
pnpm run migrate up -m test/migrations
pnpm run migrate down 0 -m test/migrations
