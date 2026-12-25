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

Gobag is an open-source command-line tool from Rehearsal. Gobag starts Postgres, Valkey, its own S3 server and a stand-in for Kafka. Gobag runs your test command with their addresses. When the command finishes, Gobag stops the services and deletes their data.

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

Postgres   real engine        wrote and read a row          18.4 ms
Valkey     real engine        wrote and read a key          0.4 ms
S3         built into Gobag   wrote and read an object      0.6 ms
Kafka      stand-in (kfake)   sent and received a message   13.5 ms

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
| S3 | `AWS_ENDPOINT_URL_S3` |
| Kafka stand-in | `KAFKA_BROKERS` |

For AWS clients, Gobag supplies placeholder credentials and a region. Gobag keeps any values you already set for `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` and `AWS_REGION`.

Create your buckets in the test setup because Gobag’s S3 server does not create buckets on first use.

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
Postgres   real engine        DATABASE_URL=postgres://postgres@127.0.0.1:5432/postgres?sslmode=disable
Valkey     real engine        REDIS_URL=redis://127.0.0.1:6379
S3         built into Gobag   AWS_ENDPOINT_URL_S3=http://127.0.0.1:9000
Kafka      stand-in (kfake)   KAFKA_BROKERS=127.0.0.1:9092

Press Ctrl-C to stop.
```

Gobag uses each service’s usual port when available. If a port is taken, Gobag picks a free port. Use the addresses Gobag prints on your machine.

## What runs

Postgres and Valkey run as separate processes. Gobag’s S3 server and the Kafka stand-in run inside Gobag.

| Service | What Gobag includes |
| --- | --- |
| Postgres | Postgres 18.7 with PL/pgSQL, contrib extensions, ICU collations, time zones and full-text search |
| Valkey | Valkey 9.0.9, the open fork of Redis |
| S3 | An S3 server written for Gobag and built into Gobag |
| Kafka stand-in | kfake from franz-go, which creates topics on first use |

Gobag cannot run tests that require Redis itself or a Redis module. A test that passes against the Kafka stand-in can still fail against Kafka.

A test that passes against Gobag’s S3 server can still fail against S3. For example, S3 can refuse an access key or an access control list (ACL) that Gobag’s S3 server accepts. Gobag’s S3 server refuses requests that need KMS, customer-provided keys or bucket policies. Tests that need IAM or a second AWS account cannot run in Gobag.

Gobag always starts all four services. The service versions and bundled Postgres extensions are fixed.

**Use Gobag only for test data.** Gobag runs Postgres with durability off. All four services listen only on `127.0.0.1` and, where available, `::1`. You can use `localhost` either way. Any local program can connect as any database user without a password. Gobag’s S3 server accepts any access key and treats every signed request as a request from the owner.

### S3 in Gobag

A request to a bucket that does not exist gets S3’s `NoSuchBucket` error. Gobag’s S3 server keeps objects up to 1 MiB in memory. Gobag’s S3 server stores each larger object in a file in the run’s temporary folder. Gobag deletes all objects when the run ends.

Gobag’s S3 server handles 49 of the 115 operations in S3’s own model. Gobag’s S3 server also accepts browser form uploads, which the model leaves out.

- **Buckets.** Create, delete and list buckets, or get a bucket’s location.
- **Objects.** Put, get, head, copy and delete objects. Delete several keys at once, read a range of bytes and set metadata and storage class.
- **Conditions.** Reads and copies support `If-Match`, `If-None-Match`, `If-Modified-Since` and `If-Unmodified-Since`. You can also set conditions on writes.
- **Uploads.** Gobag’s S3 server checks and returns CRC32, CRC32C, CRC64NVME, SHA-1 and SHA-256 checksums. Gobag’s S3 server also checks `Content-MD5`. You can stream uploads from current AWS SDKs with signed or unsigned trailers.
- **Listings.** Use `ListObjects`, `ListObjectsV2` and `ListObjectVersions` with a prefix, delimiter, markers and `max-keys`.
- **Multipart uploads.** Upload parts, copy an object into a part, list parts and uploads, and read object attributes. As on S3, each part except the last must be at least 5 MiB.
- **Versioning.** Read and delete individual versions by version ID. Version listings include delete markers.
- **Tags and ACLs.** Set and read tags and ACLs on buckets and objects.
- **Presigned URLs.** Use Signature Version 4 or Version 2.
- **Browser uploads.** Set CORS rules, send preflight requests and upload a form with a policy.
- **Object lock.** Set retention and legal holds on objects and default retention on a bucket. In governance mode, you can use the bypass header.

#### Encryption and lifecycle rules

Gobag’s S3 server accepts bucket encryption settings and the `x-amz-server-side-encryption: AES256` header. Gobag’s S3 server returns `AES256` as S3 does, but stores the data as received.

Gobag’s S3 server stores and returns lifecycle configurations. No object expires or moves. S3 applies lifecycle rules about once a day.

#### Requests Gobag’s S3 server refuses

Gobag’s S3 server returns S3’s `NotImplemented` error (status 501) for these requests. The message names the feature. The request changes nothing.

- Encryption with KMS keys or customer-provided keys (SSE-C).
- Bucket policies, public access block and ownership controls.
- Static website hosting, replication, event notifications and access logging.
- Inventory, analytics, metrics, transfer acceleration, requester pays and Intelligent-Tiering settings.
- Restoring objects from archive, S3 Select, renaming objects, appending to objects and directory buckets.
- Signature Version 4A, MFA delete and event-based holds.

The same error applies to a header or query parameter of a supported operation that Gobag’s S3 server does not act on. The exceptions are headers with no effect on a test server with one account, such as the expected bucket owner and the requester who pays.

#### Access

S3 refuses unknown access keys. Gobag’s S3 server accepts any access key. Gobag’s S3 server checks signatures only for the key pair Gobag gives your command. The pair comes from `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY` or from Gobag’s placeholder credentials. Gobag’s S3 server checks the expiry of presigned URLs for every key.

Gobag’s S3 server accepts ACLs on writes. New S3 buckets refuse ACLs by default. An unsigned request gets `AccessDenied` unless an ACL opens the bucket or object to everyone, as `public-read` and `public-read-write` do. Grants to other accounts give no additional access because Gobag’s S3 server has only one account.

#### Test results

In December 2026, we tested the Gobag commit described here on GitHub’s Linux x64 runners.

**Conformance tests.** We grouped the tests from ceph/s3-tests by feature. We corrected tests that expected a different answer from the one AWS gives. We recorded the evidence beside each correction in `tests/s3/conformance/`. We also ran the suite against RustFS and SeaweedFS.

| Group | What it covers | Gobag | RustFS 1.1.0 | SeaweedFS 4.59 |
| --- | --- | --- | --- | --- |
| Objects | buckets, objects, listings, copy, ranges, conditions, checksums | 172 of 172 | 166 of 172 | 162 of 172 |
| Application | multipart uploads, versioning, presigned URLs, browser forms, CORS, tags | 145 of 148 | 129 of 148 | 101 of 148 |
| Protection | object lock, lifecycle, encryption | 81 of 152 | 107 of 152 | 78 of 152 |
| Access | ACLs across accounts, bucket policies | 22 of 77 | 32 of 77 | 33 of 77 |

- Gobag failed three Application tests. Each test calls `CompleteMultipartUpload` twice for the same upload and expects both calls to succeed. AWS’s documentation says the second call fails with `NoSuchUpload`. Gobag’s S3 server returns `NoSuchUpload`. We have not checked the second call against S3 itself.
- All 71 Protection tests Gobag failed need encryption with KMS keys (42) or customer-provided keys (29).
- Most Access tests Gobag failed need a bucket policy (30) or ACL grants to a second account (18).
- We ran RustFS and SeaweedFS with the previous commit of the test runner. We have since corrected one Protection test.

**AWS’s recorded answers.** LocalStack’s test suite records AWS’s answers. We sent the same requests to Gobag’s S3 server and compared the status, headers and body. In the Objects and Application groups, Gobag’s answer matched AWS’s in 298 of 312 cases.

**Client tests.** We ran one 39-step test with 18 clients at both `127.0.0.1` and `localhost`. The test creates a bucket and uploads objects in one request and in parts. The clients download, copy and list objects and create presigned URLs. Other steps cover tags, versioning and deletion.

We used the AWS CLI, boto3 and the AWS SDKs for JavaScript, Go, Ruby, PHP, Java (sync and async), .NET and Rust. We also used minio-go, minio-js, mc, rclone, object_store, s3fs, DuckDB and PyArrow.

Across all clients, 1,002 steps passed and none failed. We skipped steps a client could not run. `tests/s3/clients/clients.json` gives the reason for each skip.

We have not run Gobag’s S3 server side by side with S3 itself. We compared Gobag’s answers with AWS’s recorded answers and documentation.

Run tests that need KMS, customer-provided keys, bucket policies or a second account against S3 itself.

### What the Kafka stand-in leaves out

Gobag’s Kafka stand-in supports producing, consuming, consumer groups and most admin calls. Gobag runs one broker, which reports itself as broker 0 at `127.0.0.1`. The broker has no TLS or SASL and compacts topics hourly.

We ran these projects’ test suites in December 2026.

| Test suite | Tests passed by Gobag | Tests passed by another server |
| --- | --- | --- |
| franz-go | 161 of 161 | Kafka 3.9, 155 of 155 |
| kafka-go | 140 of 154 | Kafka 3.9, 147 of 154 |
| kafkajs | 515 of 633 | Kafka 3.9, 500 of 633 |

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
| macOS on Apple Silicon | 40.1 MB | 100 MB |
| Linux ARM64 | 29.4 MB | 74 MB |
| Linux x64 | 30.9 MB | 76 MB |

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
