# The settings are those of the projects' own CI, for a single broker.
export KAFKA_VERSION=3.7.0 KAFKA_SKIP_NETTEST=1
bash "$(dirname "$0")/go-each.sh" kafka-go "$SIDE" kafka-go 60 .
export KGO_TEST_RF=1 KGO_SEEDS=127.0.0.1:9092
bash "$(dirname "$0")/go-each.sh" franz-go "$SIDE" franz-go/pkg/kgo 150 .
