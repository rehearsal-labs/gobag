# Sorts the corpus in Gobag's Postgres and, with the argument docker, in the postgres:18 image too,
# and compares the two. With the argument symbols it also sorts with a collation that skips symbols as
# well as punctuation. Run it inside gobag run.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
tools=$(mktemp -d)
npm install --prefix "$tools" --no-audit --no-fund pg@8 > /dev/null 2>&1
export PG_FROM=$tools/package.json
node "$here/corpus.mjs" > "$OUT/corpus.jsonl"
{
  echo '```'
  node "$here/sort.mjs" "$DATABASE_URL" "$OUT/corpus.jsonl" "$OUT/gobag.jsonl"
  if [ "${1:-}" = docker ]; then
    docker run -d -e POSTGRES_PASSWORD=postgres -p 5433:5432 postgres:18 > /dev/null
    until node "$here/sort.mjs" postgres://postgres:postgres@127.0.0.1:5433/postgres "$OUT/corpus.jsonl" "$OUT/docker.jsonl" 2> /dev/null; do sleep 1; done
    node "$here/sort.mjs" "$DATABASE_URL" "$OUT/corpus.jsonl" "$OUT/plain-icu.jsonl" und-x-icu
  fi
  if [ "${1:-}" = symbols ]; then
    psql -q "$DATABASE_URL" -c "CREATE COLLATION \"skips-symbols\" (provider = icu, locale = 'und-u-ka-shifted-kv-symbol')"
    node "$here/sort.mjs" "$DATABASE_URL" "$OUT/corpus.jsonl" "$OUT/symbols.jsonl" skips-symbols
  fi
  echo '```'
  if [ "${1:-}" = docker ]; then
    echo '#### Docker against Gobag'
    node "$here/compare.mjs" "$OUT/docker.jsonl" "$OUT/gobag.jsonl"
    echo '#### Docker against plain ICU, without the shifted option'
    node "$here/compare.mjs" "$OUT/docker.jsonl" "$OUT/plain-icu.jsonl" | sed '/^Pairs in/,$d'
  fi
} | tee -a "$GITHUB_STEP_SUMMARY"
