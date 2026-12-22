# Times new connections to Gobag's Postgres and to the postgres:18 image. Run it inside gobag run.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
tools=$(mktemp -d)
npm install --prefix "$tools" --no-audit --no-fund pg@8 > /dev/null 2>&1
export PG_FROM=$tools/package.json
docker run -d --network host -e POSTGRES_HOST_AUTH_METHOD=trust postgres:18 -c port=5434 -c listen_addresses=127.0.0.1 > /dev/null
docker=postgres://postgres@127.0.0.1:5434/postgres
until psql "$docker" -c 'SELECT 1' > /dev/null 2>&1; do sleep 0.5; done
{
  echo '| server | text order | median connection, ms | first comparison, ms | next comparison, ms |'
  echo '| --- | --- | --- | --- | --- |'
  node "$here/connect.mjs" gobag "$DATABASE_URL"
  node "$here/connect.mjs" docker "$docker"
} | tee -a "$GITHUB_STEP_SUMMARY" "$OUT/connect.md"
