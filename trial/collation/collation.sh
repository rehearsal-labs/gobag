# Records the Docker image's order, then measures the candidates, what each costs on first use, and a
# template made with ICU's keyword spelling. Run it on Linux with Docker.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
echo "en_US on this machine before locale-gen: $(locale -a | grep -i en_US || echo none)"
sudo locale-gen en_US.UTF-8 > /dev/null
gobag run -- bash "$here/../sort/sort.sh" docker > /dev/null
echo "Docker's upper(ß): $(docker exec "$(docker ps -q --filter publish=5433)" psql -U postgres -Atc "SELECT upper('ß')")"
gobag run -- bash -c "node '$here/candidates.mjs' \"\$DATABASE_URL\" '$OUT/docker.jsonl' 300; node '$here/first-use.mjs' \"\$DATABASE_URL\""
initdb=$(find "$RUNNER_TEMP/gobag" -path '*/bin/initdb' | head -1)
node "$here/template.mjs" "$(dirname "$(dirname "$initdb")")" "$RUNNER_TEMP/template" "$OUT/docker.jsonl"
