# The S3 judge

Decides whether a server behaves like Amazon S3. The measure is what AWS itself answered or documents, never another
server: three released S3 servers disagree with each other on 194 of 635 tests, and in 8 of 15 settled cases at least two
of them were wrong together.

```sh
tests/s3/conformance/judge.py --endpoint http://127.0.0.1:9000 --access-key gobag --secret-key gobag \
  --levels objects,application
```

It needs Python 3.12 or later, git and a network connection for the first run. The suites, a Python environment and the
results go to `build/s3-judge`. It prints a table per level and the name of each test that did not pass.
`build/s3-judge/judge.json` has the result of every test, and `ceph.log` and `records.log` have the output of pytest.
The exit code is 0 for a pass, 1 when a test of a required level fails, and 2 when the judge could not run.

Run single levels on a Mac, and all of them in GitHub Actions (`.github/workflows/s3.yml`): a full run opens about 12,000
connections. On a push to `feat/s3-**` the workflow judges the pushed commit.

## What it runs

| Suite | What it is | Decides |
|---|---|---|
| `ceph` | [ceph/s3-tests](https://github.com/ceph/s3-tests) at a fixed commit, with `corrections.patch` | Yes, for the required levels |
| `records` | [LocalStack](https://github.com/localstack/localstack)'s S3 tests, which compare whole answers with answers recorded from AWS, 437 of the 489 in February 2026 | Only with `--required-suites ceph,records` |

`levels/` says which tests of the ceph suite count for a level, which were corrected, which are left out, and why.
`records.txt` does the same for LocalStack's tests. Objects and Application must pass in full (320 tests of the ceph suite),
then the 76 tests of `protection-step2`. The others have no target.

In the records, "differ in error text" means that the status and the code of an error are right, but not its message or a
detail beside it. A record without `BlockedEncryptionTypes` is older than that field, so an extra one is no difference.

## Where the suite is corrected

A test is changed only where AWS has recorded or documented another answer. The reason and the evidence stand beside its
name in `levels/`. The evidence is LocalStack's records, the documentation of AWS, and
[aws-emulator-evaluation-suite](https://github.com/aws/aws-emulator-evaluation-suite), where AWS publishes exchanges
recorded from S3. The behaviour of an emulator or of another server is no evidence. The judge refuses to run when the
patch and the lists differ.

## Where Gobag differs on purpose

`exceptions.txt` lists the approved differences with their reasons. They apply with `--rules gobag`, the default, and
every report names the tests that they decide. `--rules aws` leaves them out.

## Judging the judge

The workflow also judges two released servers whose departures from AWS are known. RustFS must fail exactly the tests in
`servers/rustfs.txt`. SeaweedFS must fail at least those in `servers/seaweedfs.txt`, one for each behaviour that servers
commonly get wrong together. `servers/start.sh` starts them on Linux x64.

## Running it against AWS

This is prepared and has never been run against AWS. The workflow tries it out with AWS's own emulator.

```sh
export JUDGE_ACCESS_KEY=… JUDGE_SECRET_KEY=… JUDGE_ACCOUNT_ID=…
export JUDGE_SECOND_ACCESS_KEY=… JUDGE_SECOND_SECRET_KEY=… JUDGE_SECOND_ACCOUNT_ID=…
tests/s3/conformance/judge.py --aws --levels objects,application,protection-step2,protection,access,other
```

It saves every request and the whole answer in `build/s3-judge/responses`, without keys, signatures, account numbers and
the ids of owners. It also asks `questions.py`, the questions that nothing published by AWS answers. Look through the files
before you commit any of them.

- **Accounts:** two, used for nothing else. The judge deletes every bucket that it makes, and it stops when it finds a
  bucket at the start. `JUDGE_ACCOUNT_ID` must be the account of the first key pair.
- **Public access:** switch off the public access block of both accounts. The judge removes the one on each bucket and
  allows ACLs.
- **Customer keys (SSE-C):** AWS refuses them on new buckets since April 2026. The judge allows them on its own buckets.
- **KMS:** the tests with KMS need two keys in `us-east-1`, in `JUDGE_KMS_KEY` and `JUDGE_SECOND_KMS_KEY`. Without them these
  tests fail.
- **Locks:** some tests lock objects until 2030 and 2140 in governance mode. The clean-up releases them, for which the keys
  need `s3:BypassGovernanceRetention`. Locks that nobody can release last 10 seconds. Look for buckets that were left
  behind, which the logs name.
- **Cost:** about 37,000 requests, estimated at under 3 dollars with two KMS keys.

## Licences

Nothing of the suites is copied into this repository except the lines in the two patches, which come from ceph/s3-tests
(MIT, Copyright (c) 2011 New Dream Network, LLC). LocalStack's tests and records are Apache License 2.0, Copyright (c)
2017+ LocalStack contributors. The judge fetches both, with their licence files, when it runs.
