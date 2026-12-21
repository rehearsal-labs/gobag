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
Gobag 0.1.0 started the four services in 34 ms.

Postgres   real engine           wrote and read a row          17.9 ms
Valkey     real engine           wrote and read a key          0.2 ms
S3         stand-in (gofakes3)   wrote and read an object      0.6 ms
Kafka      stand-in (kfake)      sent and received a message   12.7 ms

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

**Use Gobag only for test data.** Postgres runs with durability off and listens only on `127.0.0.1`. Any local program can connect as any database user without a password.

### Startup time and package size

The first run of each Gobag version creates a Postgres template in your cache folder. Each run copies the template into a temporary folder.

We measured startup on an Apple Silicon Mac and in a Linux ARM64 container on the same Mac.

| Platform | First run | Later runs |
| --- | --- | --- |
| macOS on Apple Silicon | 0.6 to 5.2 s | 32 to 34 ms |
| Linux ARM64 | 0.3 to 0.4 s | 23 to 26 ms |

We measured four first runs on macOS and two on Linux. The later times cover twelve runs on each platform.

npm installs the platform package for your machine.

| Platform | Download | Unpacked, approximately |
| --- | --- | --- |
| macOS on Apple Silicon | 39.3 MB | 102 MB |
| Linux ARM64 | 29.9 MB | 76 MB |
| Linux x64 | 31.5 MB | 79 MB |

### Cleanup

Gobag forwards stop signals to the command Gobag started. With `gobag run -- sh -c 'a && b'`, the shell receives the signal. Gobag does not forward the signal to the shell’s children.

Pressing Ctrl-C in a terminal is different. The terminal sends the signal to the command and its children.

If Gobag is killed before cleanup, Postgres and Valkey can keep running. The next time Gobag starts services, Gobag checks for leftover processes, stops them and removes their temporary folders.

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
