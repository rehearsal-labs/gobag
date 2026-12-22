<p align="center">
  <img src="https://raw.githubusercontent.com/rehearsal-labs/gobag/main/.github/gobag.svg" width="380" alt="Gobag">
</p>

<p align="center"><strong>Run your integration tests without Docker.</strong></p>

<p align="center">
  <a href="#why-gobag">Why Gobag?</a> ·
  <a href="#getting-started">Get started</a> ·
  <a href="#connect-your-tests">Connect your tests</a> ·
  <a href="#what-runs">What runs</a>
</p>

Gobag is an open-source command-line tool from Rehearsal. Gobag starts Postgres and Valkey, plus stand-ins for S3 and Kafka, and runs your test command with their addresses. When the command finishes, Gobag stops the services and deletes their data.

## Why Gobag?

If you use Docker Compose or Testcontainers to start services for your tests, Gobag can start those services directly on your machine.

- **Start with an empty database.** Each run gets a fresh copy of Postgres. Run your migrations and tests together.
- **Run tests side by side.** Each run gets its own ports and data. Both runs can create a table with the same name.
- **Keep your test command.** Gobag passes the service addresses through environment variables and returns your command’s exit code.

Try the demo without a project. Gobag writes and reads data on each service and shows how long each step took.

```sh
npx gobag demo
```

```text
Gobag 0.1.0 started the four services in 44 ms.

Postgres   real engine           wrote and read a row          18.4 ms
Valkey     real engine           wrote and read a key          0.4 ms
S3         stand-in (gofakes3)   wrote and read an object      0.4 ms
Kafka      stand-in (kfake)      sent and received a message   13.5 ms

Gobag stopped the services and deleted their temporary folder.
```

## Getting started

From your project folder, put `npx gobag run --` before your test command.

```sh
npx gobag run -- npm test
```

Or paste this into your coding agent.

> Set up Gobag in this repository using https://raw.githubusercontent.com/rehearsal-labs/gobag/main/setup.md and tell me if I need to approve anything.

The `npx` commands require Node.js 20 or later. Gobag runs on these platforms.

- macOS 13 or later on Apple Silicon.
- Linux on x64 and ARM64 with glibc 2.27 or later and libstdc++.

Gobag does not support Intel Macs, Windows or Alpine Linux. Run Gobag as a regular user. Postgres refuses to run as root.

### Install without Node.js

Download the archive for your platform from [GitHub Releases](https://github.com/rehearsal-labs/gobag/releases). Check it against `SHA256SUMS` and extract the whole folder. Keep `gobag`, `postgres` and `valkey-server` together. Run `./gobag demo` from that folder.

Once the Homebrew formula is available, run `brew install rehearsal-labs/tap/gobag`. Use `gobag` in place of `npx gobag` in the examples.

## Connect your tests

Read each service’s address from the environment variable Gobag sets for your command.

| Service | Environment variable |
| --- | --- |
| Postgres | `DATABASE_URL` |
| Valkey | `REDIS_URL` |
| S3 stand-in | `AWS_ENDPOINT_URL_S3` |
| Kafka stand-in | `KAFKA_BROKERS` |

For AWS clients, Gobag supplies placeholder credentials and a region. Gobag keeps any values you already set for `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` and `AWS_REGION`.

The [Node.js example](examples/node) uses `pg`, `ioredis`, BullMQ, `@aws-sdk/client-s3` and `kafkajs`. The tests run a BullMQ job and deliver a message to a Kafka consumer group.

If your project uses migrations, run the migrations and tests against the same database.

```sh
npx gobag run -- sh -c 'npm run migrate && npm test'
```

### Keep the services running

To run commands from another terminal, start the services with `up`.

```sh
npx gobag up
```

```text
Postgres   real engine           DATABASE_URL=postgres://postgres@127.0.0.1:5432/postgres?sslmode=disable
Valkey     real engine           REDIS_URL=redis://127.0.0.1:6379
S3         stand-in (gofakes3)   AWS_ENDPOINT_URL_S3=http://127.0.0.1:9000
Kafka      stand-in (kfake)      KAFKA_BROKERS=127.0.0.1:9092

Press Ctrl-C to stop.
```

Gobag uses each service’s usual port when available. If a port is taken, Gobag picks a free port. Use the addresses Gobag prints on your machine.

## What runs

Postgres and Valkey run as separate processes. The S3 and Kafka stand-ins run inside Gobag.

| Service | What Gobag includes |
| --- | --- |
| Postgres | Postgres 18.7 with PL/pgSQL, contrib extensions, ICU collations, time zones and full-text search |
| Valkey | Valkey 9.0.9, the open fork of Redis |
| S3 stand-in | gofakes3, which stores objects in memory and creates buckets on first use |
| Kafka stand-in | kfake from franz-go, which creates topics on first use |

Gobag cannot run tests that require Redis itself or a Redis module. A test that passes against a stand-in can still fail against S3 or Kafka.

Gobag always starts all four services. The service versions and bundled Postgres extensions are fixed.

**Use Gobag only for test data.** Gobag runs Postgres with durability off. All four services listen only on `127.0.0.1` and, where available, `::1`. You can use `localhost` either way. Any local program can connect as any database user without a password. The S3 stand-in checks neither credentials nor signatures.

### What the stand-ins leave out

Gobag’s S3 stand-in supports put, get, head, range requests, copy, metadata, object tags, multipart uploads, versioning and listing.

- **Refused requests.** Gobag returns S3’s `NotImplemented` error (status 501) and changes nothing. This covers bucket settings (policy, lifecycle, CORS, encryption, website, public access block, replication, notifications, logging, inventory, analytics and metrics), object lock (legal hold and retention), restore, select and object attributes. Gobag also refuses appends, conditional deletes and requests to copy an object into a part of a multipart upload.
- **Ignored settings.** Gobag ignores credentials, signatures, expiry dates on presigned URLs, access control lists, encryption headers, storage class and upload checksums without an error. On reads, Gobag also ignores `If-Match` and `If-Unmodified-Since`.
- **Different results.** Gobag lists versions oldest first and returns everything for `max-keys=0`. Gobag accepts multipart uploads with parts smaller than 5 MB.

Gobag’s Kafka stand-in supports producing, consuming, consumer groups and most admin calls. Gobag runs one broker, which reports itself as broker 0 at `127.0.0.1`. The broker has no TLS or SASL and compacts topics hourly.

We ran these projects’ test suites in December 2026.

| Test suite | Tests passed by Gobag | Tests passed by another server |
| --- | --- | --- |
| ceph/s3-tests | 233 of 635 | MinIO, 343 of 635 |
| franz-go | 161 of 161 | Kafka 3.9, 155 of 155 |
| kafka-go | 140 of 154 | Kafka 3.9, 147 of 154 |
| kafkajs | 515 of 633 | Kafka 3.9, 500 of 633 |

Run tests that go beyond the basic object calls against S3 itself or a fuller S3 server.

### Text order in Postgres

Gobag creates databases with an ICU collation that skips punctuation and symbols when comparing text. The Docker Postgres image’s `en_US.utf8` collation does the same. For example, `queue2` sorts before `queue_aaa`.

On a list of 21,272 strings, 20 neighbouring pairs sorted differently in Gobag and the Docker image. Chinese, Japanese and Korean text can also sort differently on macOS and Linux. The two Postgres builds include different versions of ICU.

If your project needs another order, use `COLLATE` in a query or create your own database with `CREATE DATABASE ... TEMPLATE template0 LOCALE_PROVIDER icu ICU_LOCALE '...' LOCALE 'C'`.

In Gobag, `upper('ß')` returns `SS`. In the Docker image, the same call returns `ß`.

### Startup time and package size

On the first run, Gobag creates a Postgres template in your cache folder. Gobag does this once for each combination of Gobag version and time zone. Each run copies the template into a temporary folder and checks the copy against a checksum. If the template is damaged, Gobag writes one line to `stderr` and rebuilds the template once.

If Gobag cannot write to your cache folder, Gobag tries a private folder inside the system’s temporary folder. If that fails too, Gobag sets up Postgres on every start.

We measured startup on an Apple Silicon Mac and in a Linux ARM64 container on the same Mac.

| Platform | First run | Later runs |
| --- | --- | --- |
| macOS on Apple Silicon | 0.5 to 5.2 s | 42 to 55 ms |
| Linux ARM64 | 0.3 to 0.4 s | 26 to 32 ms |

We measured six first runs on macOS and four on Linux, then thirteen later runs on each platform. A new Postgres connection took about 1.3 ms on the Mac and 0.7 ms in the Linux container.

npm installs the platform package for your machine.

| Platform | Download | Unpacked, approximately |
| --- | --- | --- |
| macOS on Apple Silicon | 39.3 MB | 102 MB |
| Linux ARM64 | 29.9 MB | 76 MB |
| Linux x64 | 31.5 MB | 79 MB |

### Cleanup

When your command ends, Gobag stops the services and deletes the run’s temporary folder.

Gobag passes `SIGTERM`, `SIGINT` and `SIGHUP` on to every process in your command. With `gobag run -- sh -c 'a && b'`, the shell and its children receive the signal. If the command is still running 10 seconds later, Gobag kills the command, prints a message and exits with code 137.

When you press Ctrl-C, the terminal sends the signal directly to the command and its children. Gobag waits for the command without starting the 10-second timer. In the foreground of a terminal, Gobag cannot tell `kill -INT` from Ctrl-C, so Gobag does not pass `kill -INT` on.

Gobag starts a small watcher process for each run. If Gobag is killed, even with `SIGKILL`, the watcher stops the command, Postgres and Valkey and deletes the temporary folder within a few seconds. If the watcher is killed too, for example by `killall -9 gobag`, Gobag cleans up on the next start.

If Postgres or Valkey stops during a run, Gobag prints the service name and the end of its log. `gobag up` exits with code 1. `gobag run` keeps your command’s exit code. If Postgres is killed, Gobag releases its shared memory and semaphores when the run ends.

macOS allows 32 Postgres servers at a time across the machine. That limits Gobag to 32 concurrent runs on macOS. On Linux, we ran 64 at once.

In December 2026, `tests/reliability` killed Gobag at random times with four signals, ran repeated start and stop cycles, started several copies of Gobag at once and tested faults including a damaged template, a full disk, a missing server program and a killed server.

| Platform | Kills | Start and stop cycles | Concurrent runs |
| --- | --- | --- | --- |
| Linux x64 | 400 | 2,000 | 32 at once for 20 rounds |
| Linux ARM64 | 400 | 2,000 | 32 at once for 20 rounds |
| macOS | 60 | 300 | 8 at once for 5 rounds |

No run failed or left anything behind.

## Development

Building requires Go, Node.js, curl, unzip, xz, make and a C compiler. Linux also requires objdump and the static C library.

```sh
bash scripts/bundle.sh
go vet ./...
npm ci --prefix examples/node
go test ./...
node npm/assemble.cjs
bash tests/package.sh
```

The build downloads Postgres and the Valkey source and checks both against pinned SHA-256 hashes. The package test installs the local npm archives and runs Gobag.

## License

[Apache License](LICENSE)

Each platform package includes the licenses of the bundled software in `licenses/`. The macOS bundle includes the GNU libiconv source archive and rebuild script in `source/`. Run `bash source/libiconv.sh postgres/lib` from the extracted bundle to rebuild the library.
