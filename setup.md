# Set up Gobag

Use this guide when the user asks to run a project's tests with Gobag.

1. Find the services the tests use. Gobag gives Postgres, Redis, S3 and Kafka. If the tests need another service, tell the user that Gobag does not give it.
2. Find the settings the tests read for each address. Gobag sets `DATABASE_URL`, `REDIS_URL`, `AWS_ENDPOINT_URL_S3` and `KAFKA_BROKERS`. Where the project reads other names, set them from these in the test command or the test setup. Leave production settings unchanged.
3. Run `npx gobag demo` once. It shows that the four services start on this machine.
4. Run the tests with `npx gobag run -- <test command>`, for example `npx gobag run -- npm test`. Each run starts with empty services. If the project has migrations, run them in the same command: `npx gobag run -- sh -c 'npm run migrate && npm test'`.
5. If the tests pass, offer to add `gobag` to the project's dev dependencies and to its test script. Leave Docker Compose files and CI settings alone unless the user asks.

To keep the services up while the user works, `npx gobag up` prints the addresses and keeps the services up until Ctrl-C. It does not return, so ask the user to run it in their own terminal, or start it as a background task.

## What to tell the user

- Postgres and Valkey are the real engines. Valkey is the open fork of Redis.
- S3 and Kafka are stand-ins that run inside Gobag. A test that passes against them can still fail against S3 or Kafka.
- Gobag runs on macOS on Apple Silicon and on Linux on x64 and ARM64. It does not run as root.

## When something fails

- When Postgres or Valkey does not start, Gobag prints the end of its log. Show those lines to the user.
- When Gobag is killed before it stops the services, they keep running until the next Gobag start. That start stops them and deletes their folder.
