# Runs one part of the Kafka tests against Gobag's stand-in and then against Apache Kafka in Docker,
# one broker each at localhost:9092. Usage: kafka.sh <go or js>
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
if [ "$1" = go ]; then
  bash "$here/../fetch.sh" segmentio/kafka-go f64dcf2cf96c5330dc212c227de8e3015e726e8a kafka-go
  bash "$here/../fetch.sh" twmb/franz-go 0e3ee453b693ba385707791822bb79429a6a7ccf franz-go
else
  bash "$here/../fetch.sh" tulios/kafkajs 55b0b416308b9e597a5a6b97b0a6fd6b846255dc kafkajs
  (cd kafkajs && yarn install --frozen-lockfile --non-interactive --ignore-scripts > /dev/null 2>&1)
fi
SIDE=gobag bash "$here/../with-up.sh" bash "$here/kafka-$1.sh"
docker run -d --name kafka -p 9092:9092 apache/kafka:3.9.1 > /dev/null
until docker logs kafka 2>&1 | grep -q 'Kafka Server started'; do sleep 1; done
SIDE=kafka bash "$here/kafka-$1.sh"
bash "$here/table.sh"
