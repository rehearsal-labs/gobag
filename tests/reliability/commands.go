package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"syscall"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
)

func address(port int) string { return net.JoinHostPort("127.0.0.1", strconv.Itoa(port)) }

// port reads the port from one of the variables that Gobag sets for its command.
func port(variable string) int {
	number, _ := strconv.Atoi(regexp.MustCompile(`127\.0\.0\.1:(\d+)|$`).FindStringSubmatch(os.Getenv(variable))[1])
	return number
}

// helper is the command that gobag run starts: this program again. The folder on its command line
// marks the process as part of an attempt.
func helper(mode, folder string, values []string) int {
	began, err := time.Now(), error(nil)
	signals := make(chan os.Signal, 4)
	switch mode {
	case "first", "together":
		fmt.Println(began.UnixNano())
		if err = useDatabases(values[0]); err != nil || mode == "first" {
			break
		}
		fmt.Println("ready")
		for deadline := began.Add(5 * time.Minute); read(folder+"go") == "" && time.Now().Before(deadline); {
			time.Sleep(20 * time.Millisecond)
		}
	case "wait":
		signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
		fmt.Println("ready")
		select {
		case received := <-signals:
			fmt.Println("received", received)
			return 1
		case <-time.After(5 * time.Minute):
		}
	case "stubborn":
		signal.Ignore(syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
		fmt.Println("ready")
		time.Sleep(5 * time.Minute)
	case "password":
		_, err = valkey(port("REDIS_URL"), "CONFIG", "SET", "requirepass", "secret")
	case "hold":
		length, _ := time.ParseDuration(values[0])
		err = holdAll(length)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

// wholeDatabase reads every table of the postgres database, and the size of every table and
// index. Postgres checks each page it reads, so a missing or damaged file shows here.
const wholeDatabase = `do $$ declare one regclass; count bigint; total bigint := 0; begin
	for one in select oid from pg_class where relkind in ('r', 't', 'm') loop
		execute format('select count(*) from %s', one) into count; total := total + count;
	end loop;
	perform set_config('reliability.rows', total::text, false); end $$;
	select count(*) || ' relations, ' || sum(pg_relation_size(oid)) || ' bytes, ' || current_setting('reliability.rows') || ' rows' from pg_class`

func useDatabases(whole string) error {
	seen, err := postgres(port("DATABASE_URL"), wholeDatabase)
	if err != nil {
		return fmt.Errorf("the first query failed: %w", err)
	}
	fmt.Println(seen[0][0])
	if whole != "" && seen[0][0] != whole {
		return fmt.Errorf("the first query saw %s, a whole database has %s", seen[0][0], whole)
	}
	return errors.Join(demoPostgres(port("DATABASE_URL")), demoValkey(port("REDIS_URL")))
}

// holdAll writes and reads a new value on every service, round after round.
func holdAll(length time.Duration) error {
	client, err := kgo.NewClient(kgo.SeedBrokers(os.Getenv("KAFKA_BROKERS")), kgo.AllowAutoTopicCreation(), kgo.DefaultProduceTopic("notes"),
		kgo.ConsumeTopics("notes"), kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()))
	if err != nil {
		return err
	}
	defer client.Close()
	rounds := 0
	for began := time.Now(); time.Since(began) < length; time.Sleep(50 * time.Millisecond) {
		limit, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		note := fmt.Sprintf("note %d", rounds)
		rows, postgresError := postgres(port("DATABASE_URL"), "create table if not exists notes (note text); insert into notes values ('"+note+"'); select max(note) from notes where note = '"+note+"'")
		_, valkeyError := valkey(port("REDIS_URL"), "SET", "note", note)
		value, readError := valkey(port("REDIS_URL"), "GET", "note")
		kafkaError := client.ProduceSync(limit, kgo.StringRecord(note)).FirstErr()
		records := client.PollFetches(limit).Records()
		cancel()
		err := errors.Join(postgresError, valkeyError, readError, demoS3(port("AWS_ENDPOINT_URL_S3")), kafkaError)
		if err != nil || rows[0][0] != note || value != note || len(records) != 1 || string(records[0].Value) != note {
			return fmt.Errorf("round %d after %s: Postgres %q, Valkey %q, %d messages: %w", rounds, time.Since(began), rows, value, len(records), err)
		}
		rounds++
	}
	fmt.Printf("%d rounds of writing and reading on all four services\n", rounds)
	return nil
}
