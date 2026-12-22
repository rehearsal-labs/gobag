# Set up Gobag

Use this guide when the user asks to run a project's tests with Gobag.

1. Find the services the tests use. Gobag starts Postgres and Valkey, plus stand-ins for S3 and Kafka. Tell the user which services Gobag cannot start, including Redis itself or a Redis module.
2. Find the settings the tests read for each address. Gobag sets `DATABASE_URL`, `REDIS_URL`, `AWS_ENDPOINT_URL_S3` and `KAFKA_BROKERS`. If the tests read different environment variables, copy Gobag's values into those variables in the test command or test setup. Leave production settings unchanged.
3. Run `npx gobag demo` once. Check that the demo can write and read data on each service.
4. Run the tests with `npx gobag run -- <test command>`, for example `npx gobag run -- npm test`. Each run starts with fresh test data. If the project has migrations, run them in the same command: `npx gobag run -- sh -c 'npm run migrate && npm test'`.
5. If the tests pass, offer to add `gobag` as a development dependency and update the test script. Leave Docker Compose files and CI settings alone unless the user asks.

To keep the services running between commands, use `npx gobag up`. Gobag prints the service addresses. Run `npx gobag up` in the background or ask the user to run the command in a separate terminal. Ctrl-C stops the services.

## What to tell the user

- Postgres and Valkey are the real engines. Valkey is the open fork of Redis.
- S3 and Kafka are stand-ins that run inside Gobag. The S3 stand-in supports the basic object calls and refuses requests for features it lacks with `NotImplemented`. A test that passes against a stand-in can still fail against S3 or Kafka.
- Gobag requires macOS 13 or later on Apple Silicon, or Linux on x64 or ARM64 with glibc 2.27 or later and libstdc++. Run Gobag as a regular user. The `npx` commands require Node.js 20 or later.
- Use Gobag only for test data. Postgres runs with durability off. Any local program can connect as any database user without a password.

## When something fails

- If Gobag prints the end of the Postgres or Valkey log, show those lines to the user.
- If a test gets `NotImplemented` (status 501) from the S3 address, the test uses a feature the stand-in lacks. Tell the user that the test needs S3 itself or a fuller S3 server.
- If Gobag is killed, its watcher stops the services and deletes the temporary folder within a few seconds. Nothing needs to be cleaned up by hand.
