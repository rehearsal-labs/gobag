# Starts Postgres in Docker four times beside Gobag's, and copies the pg-boss checkout once per lane.
# Sets $sides (name:host:port) and $lanes. Sourced by the scripts that repeat pg-boss's tests. ONLY, a
# pattern, limits the sides.
password=postgres
docker run -d --name default -e POSTGRES_PASSWORD=$password postgres:18 > /dev/null
# The same image with the three durability settings that Gobag turns off.
docker run -d --name relaxed -e POSTGRES_PASSWORD=$password postgres:18 -c fsync=off -c synchronous_commit=off -c full_page_writes=off > /dev/null
# As Gobag's in durability and in network path: on the machine's own 127.0.0.1, with no bridge between.
docker run -d --name host --network host -e POSTGRES_PASSWORD=$password postgres:18 -c port=5434 -c listen_addresses=127.0.0.1 -c fsync=off -c synchronous_commit=off -c full_page_writes=off > /dev/null
# The same again without a password, which Gobag does not ask for either.
docker run -d --name trust --network host -e POSTGRES_HOST_AUTH_METHOD=trust postgres:18 -c port=5435 -c listen_addresses=127.0.0.1 -c fsync=off -c synchronous_commit=off -c full_page_writes=off > /dev/null
address() { docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$1"; }
# The project's CI reaches Postgres on the Docker network too, not through a published port.
sides="gobag:127.0.0.1:$(node -p 'new URL(process.env.DATABASE_URL).port') docker:$(address default):5432 docker-durability-off:$(address relaxed):5432 docker-same-path:127.0.0.1:5434 docker-same-path-no-password:127.0.0.1:5435"
# A second Gobag whose databases use plain ICU order, without the shifted option.
[ -z "${SECOND_GOBAG:-}" ] || sides="$sides gobag-plain-icu:127.0.0.1:$(node -p 'new URL(process.env.SECOND_GOBAG).port')"
sides=$(tr ' ' '\n' <<< "$sides" | grep -E "^(${ONLY:-.*}):")
lanes=6
for side in $sides; do
  IFS=: read -r name host port <<< "$side"
  order=
  [ "$name" != gobag-plain-icu ] || order="TEMPLATE template0 LOCALE_PROVIDER icu ICU_LOCALE 'und' LOCALE 'C'"
  until PGPASSWORD=$password psql -h "$host" -p "$port" -U postgres -c 'SELECT 1' > /dev/null 2>&1; do sleep 0.5; done
  for lane in $(seq $lanes); do PGPASSWORD=$password psql -q -h "$host" -p "$port" -U postgres -c "CREATE DATABASE pgboss$lane $order"; done
done
# Each lane has its own database, whose name the project reads from this file only.
for lane in $(seq $lanes); do
  cp -al . "../lane$lane"
  sed "s/\"pgboss\"/\"pgboss$lane\"/" test/config.json > config.tmp && rm "../lane$lane/test/config.json" && mv config.tmp "../lane$lane/test/config.json"
done
