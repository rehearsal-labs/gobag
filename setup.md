# Set up Gobag

Use this guide when the user asks to run a project's tests with Gobag.

1. Find the services the tests use. Gobag starts Postgres, Valkey, its own S3 server and a stand-in for Kafka. Tell the user which services Gobag cannot start, including Redis itself or a Redis module.
2. Find the settings the tests read for each address. Gobag sets `DATABASE_URL`, `REDIS_URL`, `AWS_ENDPOINT_URL_S3` and `KAFKA_BROKERS`. If the tests read different environment variables, copy Gobag's values into those variables in the test command or test setup. The tests must create the S3 buckets they use. If the tests relied on a bucket appearing on first use, add a `CreateBucket` call to the test setup. Leave production settings unchanged.
3. Run `npx gobag demo` once. Check that the demo can write and read data on each service.
4. Run the tests with `npx gobag run -- <test command>`, for example `npx gobag run -- npm test`. Each run starts with fresh test data. If the project has migrations, run them in the same command: `npx gobag run -- sh -c 'npm run migrate && npm test'`.
5. If the tests pass, offer to add `gobag` as a development dependency and update the test script. Leave Docker Compose files and CI settings alone unless the user asks.

To keep the services running between commands, use `npx gobag up`. Gobag prints the service addresses. Run `npx gobag up` in the background or ask the user to run the command in a separate terminal. Ctrl-C stops the services.

## What to tell the user

- Postgres and Valkey are the real engines. Valkey is the open fork of Redis.
- Gobag's own S3 server and the Kafka stand-in run inside Gobag. A test that passes against Gobag's S3 server can still fail against S3. A test that passes against the Kafka stand-in can still fail against Kafka.
- The S3 client must sign requests. Every AWS SDK signs requests by default. An unsigned request gets `AccessDenied` unless the bucket or object is public.
- Gobag requires macOS 13 or later on Apple Silicon, or Linux on x64 or ARM64 with glibc 2.27 or later and libstdc++. Run Gobag as a regular user. The `npx` commands require Node.js 20 or later.
- Use Gobag only for test data. Postgres runs with durability off. Any local program can connect as any database user without a password.

## When something fails

- If Gobag prints the end of the Postgres or Valkey log, show those lines to the user.
- If a test gets `NotImplemented` (status 501) from the S3 address, read the error message. The message names the feature Gobag's S3 server lacks. Tell the user that the test needs S3 itself.
- If Gobag is killed, its watcher stops the services and deletes the temporary folder within a few seconds. Nothing needs to be cleaned up by hand.
