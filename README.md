Draft README. A public README replaces it before the first release.

# Gobag

Gobag gives a project's tests Postgres, Redis, S3 and Kafka without Docker. It starts the four services on free ports and runs the tests with their addresses. Then it stops the services and deletes their data.

```sh
npx gobag run -- npm test
```

## Commands

- `gobag run -- <command>` starts the services and runs the command. When the command ends, Gobag stops the services and exits with the command's exit code.
- `gobag up` starts the services on their usual ports and keeps them up until Ctrl-C. When a usual port is taken, Gobag uses a free one and prints it.
- `gobag demo` starts the services, then writes and reads on each one. It prints how long each step took and stops the services.

The command gets these variables:

| Variable              | Value                                                            |
| --------------------- | ---------------------------------------------------------------- |
| `DATABASE_URL`        | `postgres://postgres@127.0.0.1:<port>/postgres?sslmode=disable` |
| `REDIS_URL`           | `redis://127.0.0.1:<port>`                                       |
| `AWS_ENDPOINT_URL_S3` | `http://127.0.0.1:<port>`                                        |
| `KAFKA_BROKERS`       | `127.0.0.1:<port>`                                               |

AWS clients refuse to start without credentials and a region. So when `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` or `AWS_REGION` is not set, Gobag sets a placeholder. The S3 stand-in checks none of them.

## What is real and what is a stand-in

| Service  | What runs                                                                  |
| -------- | -------------------------------------------------------------------------- |
| Postgres | Postgres 18.7, the real engine, as a separate process                     |
| Redis    | Valkey 9.0.9, the real engine, as a separate process. Valkey is the open fork of Redis. |
| S3       | gofakes3, a stand-in that runs inside Gobag                               |
| Kafka    | kfake from franz-go, a stand-in that runs inside Gobag                    |

A stand-in answers the usual calls of the real service, but it is not the real service. A test that passes against a stand-in can still fail against S3 or Kafka.

- Postgres runs with durability off, and Valkey saves nothing to disk. Both listen on 127.0.0.1 only.
- The first run of each Gobag version creates a Postgres template folder in the user's cache folder. Each run copies it.
- Postgres includes PL/pgSQL, the contrib extensions and ICU collations. It leaves out PL/Perl, PL/Python and PL/Tcl. On macOS it also leaves out the xml2 extension.
- The S3 stand-in keeps objects in memory and creates a bucket on first use.
- The Kafka stand-in has one broker. It creates a topic on first use with one partition, as Kafka does.

The example in `examples/node` uses `pg`, `ioredis` with a BullMQ job, `@aws-sdk/client-s3` and `kafkajs`. None of them needs `forcePathStyle` or another special setting.

## Platforms

- macOS 13 or later on Apple Silicon.
- Linux on x64 and ARM64 with glibc 2.27 or later and libstdc++. Alpine and other musl systems are not supported.

Gobag does not run as root, because Postgres refuses to.

## Build and test

Building needs Go, Node.js, curl, unzip, xz, make and a C compiler. On Linux it also needs objdump and the static C library (`binutils` and `libc6-dev` on Debian).

```sh
bash scripts/bundle.sh           # builds build/<platform>
go vet ./...
(cd examples/node && npm ci)
go test ./...
node npm/assemble.cjs            # packs the npm packages into dist/
bash tests/package.sh            # installs them into an empty folder and runs gobag demo
```

`scripts/bundle.sh` downloads Postgres from zonky's embedded-postgres-binaries and the Valkey source, checks both against pinned SHA-256 hashes, trims Postgres and builds Valkey. The licences of the programs in each platform package are in its `licenses/` folder.

Gobag is licensed under Apache-2.0.
