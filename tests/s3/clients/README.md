# Real S3 clients against Gobag's S3 server

Eighteen clients play one story: they create buckets, write and read objects, list, copy, delete, upload in parts, sign addresses and so on. Each client keeps its default configuration, so a pass means that it works with Gobag's server out of the box.

`story.py` holds the steps, what is sent and what must come back. What the client says is not enough: after a write, a signed request without any client reads what the server really stored.

## Run it

Play the story with one client against the server that the environment names:

```sh
python3 tests/s3/clients/run.py boto3 --setup
gobag run -- python3 tests/s3/clients/run.py boto3
```

`--setup` fetches and builds the client from its lock file. For `aws-cli`, `mc` and `rclone` it fetches the program for Linux x64; elsewhere the runner takes the one on your `PATH`.

| Option | Use |
| --- | --- |
| `--level objects` | Stop before multipart uploads, presigned addresses, versions, tags and checksums |
| `--step copy` | Play one step. You can repeat it |
| `--localhost` | Use `http://localhost`, where many clients put the bucket into the host name |
| `--server rustfs` | Do not fail where `departures.json` says that this server differs from AWS |
| `--wire` | Record what the client sends |

The workflow [S3 clients](../../../.github/workflows/s3-clients.yml) plays the whole story with every client at both addresses, and shows one table of clients and steps.

- A push to `feat/s3-**` tests the server in that commit.
- A push to `s3/**` tests the server at `SERVER_REF`. It also plays the story against RustFS, to check the story itself.
- A manual run tests the server you choose.

A step ends in one of five ways:

- **passed**
- **failed**
- **not served yet**: the server answered 501 in a step that needs multipart uploads, versions or tags. A 501 in any other step is a failure.
- **departs**: the server under test is known to differ from AWS here.
- **not applicable**: the client has no such call. `clients.json` gives the reason.

## Add a client or a step

A client is a small program in its own folder. It reads one operation per line as JSON and answers each with a line: `{"ok": {...}}`, or `{"error": {"code", "status", "message"}}` with what the client reports. Register it in `clients.json`. It holds no expectations, so all clients are judged alike.

A step is a function in `story.py`. It names the AWS documentation or the recorded AWS answer that it rests on.

## What a client needs besides Gobag's variables

These clients do not work with `AWS_ENDPOINT_URL_S3`, the key pair and `AWS_REGION` alone.

| Client | What to add |
| --- | --- |
| PyArrow | `endpoint_override`. Without it PyArrow asks Amazon |
| DuckDB | A secret with `ENDPOINT`, `USE_SSL false` and `URL_STYLE 'path'` |
| minio-go, minio-js | Host, port and "no TLS", which they take as arguments |
| MinIO mc | An alias. `mc alias set` refuses the secret `gobag`, because it wants at least eight characters. `MC_HOST_<alias>=http://gobag:gobag@127.0.0.1:<port>` works |
| rclone | A remote of type `s3` with `provider = Other` and `env_auth = true` |
| Rust object_store | `AWS_ALLOW_HTTP=true` |
| AWS SDK for .NET | `Protocol = Protocol.HTTP` for a presigned address. The default is https, whatever the endpoint says |
| boto3 | `AWS_DEFAULT_REGION` for a region other than us-east-1. boto3 ignores `AWS_REGION` |

## What each client sends for 20 MB

`put-file` sends 20 MiB and one byte from a file with one call. `put-stream` sends the same from a stream of unknown length, or through the client's helper for one. Recorded over plain http on 23 December 2026.

| Client | Step | Request | `x-amz-content-sha256` | `Content-Encoding` | Length | Largest chunk | Checksum | `Expect` |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| AWS CLI v2 | put-file | PutObject | SHA-256 of the body | - | Content-Length | - | crc64nvme header | 100-continue |
| AWS CLI v2 | put-stream | UploadPart | SHA-256 of the body | - | Content-Length | - | crc64nvme header | 100-continue |
| boto3 | put-file | PutObject | SHA-256 of the body | - | Content-Length | - | crc32 header | 100-continue |
| boto3 | put-stream | UploadPart | SHA-256 of the body | - | Content-Length | - | crc32 header | 100-continue |
| AWS SDK for JavaScript v3 | put-file | PutObject | STREAMING-UNSIGNED-PAYLOAD-TRAILER | aws-chunked | Transfer-Encoding: chunked, x-amz-decoded-content-length | 65,536 | crc32 trailer | 100-continue |
| AWS SDK for JavaScript v3 | put-stream | UploadPart | SHA-256 of the body | - | Content-Length | - | crc32 header | 100-continue on some parts |
| AWS SDK for Go v2 | put-file | PutObject | SHA-256 of the body | - | Content-Length | - | crc32 header | 100-continue |
| AWS SDK for Go v2 | put-stream | UploadPart | SHA-256 of the body | - | Content-Length | - | crc32 header | 100-continue on some parts |
| minio-go | put-file | PutObject | STREAMING-AWS4-HMAC-SHA256-PAYLOAD | aws-chunked | Content-Length, x-amz-decoded-content-length | 65,536 | - | - |
| minio-go | put-stream | UploadPart | STREAMING-AWS4-HMAC-SHA256-PAYLOAD | aws-chunked | Content-Length, x-amz-decoded-content-length | 65,536 | - | - |
| MinIO mc | put-file | PutObject | STREAMING-AWS4-HMAC-SHA256-PAYLOAD | - | Content-Length, x-amz-decoded-content-length | 65,536 | - | - |
| MinIO mc | put-stream | UploadPart | STREAMING-AWS4-HMAC-SHA256-PAYLOAD | - | Content-Length, x-amz-decoded-content-length | 65,536 | crc32c header | - |
| minio-js | put-file | PutObject | SHA-256 of the body | - | Content-Length | - | - | - |
| minio-js | put-stream | UploadPart | SHA-256 of the body | - | Content-Length | - | content-md5 header | - |
| rclone | put-file | PutObject | UNSIGNED-PAYLOAD | - | Content-Length | - | content-md5 header | 100-continue |
| rclone | put-stream | UploadPart | SHA-256 of the body | - | Content-Length | - | content-md5 header | 100-continue on some parts |
| AWS SDK for Ruby v3 | put-file | PutObject | SHA-256 of the body | - | Content-Length | - | crc32 header | 100-continue |
| AWS SDK for Ruby v3 | put-stream | UploadPart | SHA-256 of the body | - | Content-Length | - | crc32 header | 100-continue |
| AWS SDK for PHP v3 | put-file | PutObject | SHA-256 of the body | - | Content-Length | - | crc32 header | 100-continue |
| AWS SDK for PHP v3 | put-stream | UploadPart | SHA-256 of the body | - | Content-Length | - | crc32 header | 100-continue on some parts |
| AWS SDK for Java v2, sync | put-file | PutObject | STREAMING-AWS4-HMAC-SHA256-PAYLOAD-TRAILER | aws-chunked | Content-Length, x-amz-decoded-content-length | 131,072 | crc32 trailer, signed | 100-continue |
| AWS SDK for Java v2, sync | put-stream | PutObject | STREAMING-AWS4-HMAC-SHA256-PAYLOAD-TRAILER | aws-chunked | Content-Length, x-amz-decoded-content-length | 131,072 | crc32 trailer, signed | 100-continue |
| AWS SDK for Java v2, async | put-file | PutObject | STREAMING-UNSIGNED-PAYLOAD-TRAILER | aws-chunked | Content-Length, x-amz-decoded-content-length | 131,072 | crc32 trailer | 100-continue |
| AWS SDK for Java v2, async | put-stream | UploadPart | STREAMING-UNSIGNED-PAYLOAD-TRAILER | aws-chunked | Content-Length, x-amz-decoded-content-length | 131,072 | crc32 trailer | 100-continue |
| AWS SDK for .NET v4 | put-file | PutObject | STREAMING-AWS4-HMAC-SHA256-PAYLOAD-TRAILER | aws-chunked | Content-Length, x-amz-decoded-content-length | 81,920 | crc32 trailer, signed | 100-continue |
| AWS SDK for .NET v4 | put-stream | UploadPart | STREAMING-AWS4-HMAC-SHA256-PAYLOAD-TRAILER | aws-chunked | Content-Length, x-amz-decoded-content-length | 81,920 | crc32 trailer, signed | 100-continue |
| AWS SDK for Rust | put-file | PutObject | STREAMING-AWS4-HMAC-SHA256-PAYLOAD-TRAILER | aws-chunked | Content-Length, x-amz-decoded-content-length | 65,536 | crc32 trailer, signed | - |
| Rust object_store | put-file | PutObject | SHA-256 of the body | - | Content-Length | - | - | - |
| Rust object_store | put-stream | UploadPart | SHA-256 of the body | - | Content-Length | - | - | - |

"Signed" means that `x-amz-trailer-signature` follows the trailer. mc sends aws-chunked bodies without saying so in `Content-Encoding`.

## Addresses

At `http://127.0.0.1` all these clients put the bucket into the path. At `http://localhost` the AWS SDKs for JavaScript, Go, Ruby, PHP, Java, .NET and Rust send it to `<bucket>.localhost`. The AWS CLI, boto3, minio-go, minio-js, mc, rclone and object_store stay with the path.

Presigned addresses use Signature Version 4, except in boto3. It signs with Version 2 in us-east-1: `AWSAccessKeyId`, `Signature` and `Expires`.

The AWS SDK for JavaScript adds `x-amz-checksum-crc32=AAAAAA==` to a presigned PUT, the checksum of an empty body. S3 ignores checksums in the query, and so must a server that this client can use.

## Where the expectations come from

Every step names its source, and all but these rest on AWS documentation or on an answer recorded from AWS:

- **The checksum in a presigned address is ignored.** Others measured this on S3: [versity/versitygw#2580](https://github.com/versity/versitygw/issues/2580) and [gaul/s3proxy#1292](https://github.com/gaul/s3proxy/pull/1292). We did not repeat it.
- **Changes to a bucket are visible at once.** The story expects this of a local server. S3 may take a while to list a new bucket, to forget a deleted one or to switch on versions.

The story has not been played against S3 itself.

RustFS 1.1.0 passes the story except for three steps, listed with the reasons in `departures.json`.
