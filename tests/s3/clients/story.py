"""The story every S3 client plays: the steps, what is sent, and what must come back.

A step asks the client to do something through `s.do(operation, ...)` and compares the answer with what was
sent. `s.plain(...)` is a signed request made without any client: it shows what the server really stored.
Every step makes its own objects, so one failure does not cause the next.

`basis` says why real S3 answers this way. A basis that starts with UNCONFIRMED is an expectation for which we
found neither AWS documentation nor a recorded AWS answer.
"""

import base64
import copy as copies
import hashlib
import http.client
import os
import random
import time
import urllib.parse

MIB = 1024 * 1024
LARGE = 20 * MIB + 1  # One byte more than 20 MiB, so that no chunk or part size divides it.
API = "https://docs.aws.amazon.com/AmazonS3/latest/API/"
GUIDE = "https://docs.aws.amazon.com/AmazonS3/latest/userguide/"
RECORDED = ", AWS's answer recorded in localstack/localstack tests/aws/services/s3/test_s3.snapshot.json: "
CONTENT = {
    "content_type": "text/csv",
    "cache_control": "max-age=60",
    "content_disposition": 'attachment; filename="report.csv"',
    "content_language": "de",
}
METADATA = {"colour": "blue green", "number": "42"}
STEPS = []


class Mismatch(Exception):
    """The answer is not the one S3 gives."""


def step(level, title, basis, only=None, needs=None):
    """`only` names the kind of client that plays the step. `needs` names a part of S3 that a server may not serve yet:
    its answer 501 is then not a failure."""
    def add(play):
        name = play.__name__.replace("_", "-")
        STEPS.append({"name": name, "level": level, "title": title, "basis": basis, "only": only, "needs": needs, "play": play})
        return play

    return add


def equal(what, got, expected):
    if got != expected:
        raise Mismatch(f"{what}: expected {short(expected)}, got {short(got)}")


def holds(what, got, sent):
    """Everything sent is there. Some clients add entries of their own, such as rclone's mtime."""
    equal(what, {name: got.get(name) for name in sent}, sent)


def short(value):
    text = repr(value)
    return text if len(text) <= 160 else f"{text[:120]}... ({len(value)} long)"


def etag(value):
    return (value or "").strip('"')


def md5(body):
    return hashlib.md5(body).hexdigest()


# Buckets


@step("objects", "The client's own check when it is pointed at a server", API + "ErrorResponses.html (NoSuchBucket)",
      only="client that checks the server first")
def server_check(s):
    s.do("check_server")


@step("objects", "A missing bucket is NoSuchBucket and is not created", API + "ErrorResponses.html")
def missing_bucket(s):
    bucket = s.name()
    s.refused("NoSuchBucket", 404, "list", bucket=bucket)
    s.refused("NoSuchBucket", 404, "put", bucket=bucket, key="key", file=s.file(b"body"))
    equal("status of the bucket afterwards", s.plain("HEAD", bucket)[0], 404)


@step("objects", "Create a bucket, find it by name and in the list", API + "API_CreateBucket.html")
def create_bucket(s):
    bucket = s.name()
    s.do("create_bucket", bucket=bucket)
    s.do("head_bucket", bucket=bucket)
    equal("bucket is listed", bucket in s.do("list_buckets")["buckets"], True)
    equal("status of the bucket", s.plain("HEAD", bucket)[0], 200)


@step("objects", "Creating your own bucket again succeeds in us-east-1 and keeps its objects",
      API + "API_CreateBucket.html (BucketAlreadyOwnedByYou)")
def create_bucket_again(s):
    bucket = s.name()
    s.do("create_bucket", bucket=bucket)
    s.do("put", bucket=bucket, key="kept", file=s.file(b"body"))
    s.do("create_bucket", bucket=bucket)
    s.stored(bucket, "kept", b"body")


@step("objects", "A bucket in eu-central-1 reports its region, and creating it again is a conflict",
      API + "API_CreateBucket.html, " + API + "API_GetBucketLocation.html")
def create_bucket_elsewhere(s):
    bucket = s.name()
    with s.in_region("eu-central-1") as elsewhere:
        elsewhere.do("create_bucket", bucket=bucket)
        equal("region", elsewhere.do("bucket_location", bucket=bucket)["region"], "eu-central-1")
        elsewhere.refused("BucketAlreadyOwnedByYou", 409, "create_bucket", bucket=bucket)
    # S3 reports us-east-1 as an empty value.
    equal("region of the first bucket", s.do("bucket_location", bucket=s.bucket).get("region") or "us-east-1", "us-east-1")


# Uploads


@step("objects", "A zero-byte object", API + "API_PutObject.html")
def put_empty(s):
    s.round_trip("put", "empty", b"")


@step("objects", "A small object with its content headers", API + "API_PutObject.html")
def put_small(s):
    s.round_trip("put", "small.csv", b"a,b\n1,2\n", **CONTENT)


@step("objects", "20 MB from a file, in one request", API + "sigv4-streaming.html")
def put_file(s):
    s.round_trip("put_file", "large", s.random(LARGE), content_type="application/x-large")


@step("objects", "20 MB from a stream of unknown length", GUIDE + "checking-object-integrity-upload.html", needs="multipart")
def put_stream(s):
    body = s.random(LARGE)
    s.do("put_stream", bucket=s.bucket, key="streamed", file=s.file(body))
    s.stored(s.bucket, "streamed", body)
    equal("size", s.do("head", bucket=s.bucket, key="streamed")["size"], LARGE)
    equal("bytes read back", s.read("streamed") == body, True)


@step("objects", "Keys with spaces, slashes, unicode and reserved characters", GUIDE + "object-keys.html")
def keys(s):
    s.keys("keys/", ["keys/a b/c  d.txt", "keys/ünï/日本語 😀.txt", "keys/plus+percent%25&=?#'(1).txt"])


@step("objects", "A key that ends in a slash", GUIDE + "using-folders.html")
def key_ends_in_slash(s):
    s.keys("folders/", ["folders/one/"])


@step("objects", "A key with two slashes in a row", GUIDE + "object-keys.html" + RECORDED + "test_put_get_object_special_character")
def key_with_two_slashes(s):
    s.keys("slashes/", ["slashes/two//in-a-row"])


@step("objects", "User metadata comes back as sent", GUIDE + "UsingMetadata.html")
def metadata(s):
    s.do("put", bucket=s.bucket, key="metadata", file=s.file(b"body"), metadata=METADATA)
    holds("stored metadata", s.stored(s.bucket, "metadata", b"body")["metadata"], METADATA)
    holds("metadata", s.do("head", bucket=s.bucket, key="metadata")["metadata"], METADATA)


# Reads


@step("objects", "Head gives size, ETag and date, and 404 for a missing key", API + "API_HeadObject.html")
def head(s):
    s.do("put", bucket=s.bucket, key="head", file=s.file(b"12345"))
    got = s.do("head", bucket=s.bucket, key="head")
    equal("size", got["size"], 5)
    equal("ETag", etag(got["etag"]), md5(b"12345"))
    equal("has a date", bool(got["last_modified"]), True)
    s.refused(None, 404, "head", bucket=s.bucket, key="missing")


@step("objects", "The last bytes of an object", API + "API_GetObject.html")
def suffix_range(s):
    body = s.random(1000)
    s.do("put", bucket=s.bucket, key="suffix", file=s.file(body))
    equal("last 5 bytes", s.read("suffix", range="bytes=-5"), body[-5:])


@step("objects", "A range from the middle", API + "API_GetObject.html")
def middle_range(s):
    body = s.random(1000)
    s.do("put", bucket=s.bucket, key="range", file=s.file(body))
    equal("bytes 10 to 19", s.read("range", range="bytes=10-19"), body[10:20])


@step("objects", "A range past the end is InvalidRange", API + "ErrorResponses.html (InvalidRange)")
def range_past_the_end(s):
    s.do("put", bucket=s.bucket, key="short", file=s.file(b"body"))
    s.refused("InvalidRange", 416, "get", bucket=s.bucket, key="short", file=s.out(), range="bytes=2000-2010")


@step("objects", "List with a prefix, a delimiter and small pages", API + "API_ListObjectsV2.html")
def list_folders(s):
    names = ["tree/a/1", "tree/a/2", "tree/b/1", "tree/top", "tree/zed"]
    for name in reversed(names):
        s.do("put", bucket=s.bucket, key=name, file=s.file(b"body"))
    got = s.do("list", bucket=s.bucket, prefix="tree/", delimiter="/", page_size=2)
    equal("keys", got["keys"], ["tree/top", "tree/zed"])
    equal("prefixes", got["prefixes"], ["tree/a/", "tree/b/"])
    equal("keys below a prefix", s.do("list", bucket=s.bucket, prefix="tree/a/")["keys"], names[:2])


@step("objects", "List 1,050 keys over more than one page", API + "API_ListObjectsV2.html")
def list_pages(s):
    names = [f"{number:04}" for number in range(1050)]
    folder = s.folder_of(names)
    s.do("put_many", bucket=s.bucket, prefix="many/", folder=folder)
    equal("keys", s.do("list", bucket=s.bucket, prefix="many/")["keys"], [f"many/{name}" for name in names])


@step("objects", "Conditional reads: 304 for the same ETag, 412 for another", API + "API_GetObject.html")
def conditional_read(s):
    s.do("put", bucket=s.bucket, key="condition", file=s.file(b"body"))
    same, other = f'"{md5(b"body")}"', f'"{md5(b"other")}"'
    s.refused(None, 304, "get", bucket=s.bucket, key="condition", file=s.out(), if_none_match=same)
    s.refused("PreconditionFailed", 412, "get", bucket=s.bucket, key="condition", file=s.out(), if_match=other)
    equal("bytes", s.read("condition", if_match=same), b"body")


@step("objects", "If-None-Match: * wins once and loses the second time", GUIDE + "conditional-writes.html")
def conditional_write(s):
    s.do("put", bucket=s.bucket, key="lock", file=s.file(b"first"), if_none_match="*")
    s.refused("PreconditionFailed", 412, "put", bucket=s.bucket, key="lock", file=s.file(b"second"), if_none_match="*")
    s.stored(s.bucket, "lock", b"first")


# Copies and deletes


@step("objects", "A copy keeps bytes, headers and metadata", API + "API_CopyObject.html")
def copy(s):
    source, target = "copy/from ü +.txt", "copy/to ü +.txt"
    s.do("put", bucket=s.bucket, key=source, file=s.file(b"body"), content_type="text/csv", metadata=METADATA)
    s.do("copy", bucket=s.bucket, key=target, source_key=source)
    got = s.stored(s.bucket, target, b"body", content_type="text/csv")
    holds("metadata of the copy", got["metadata"], METADATA)


@step("objects", "A copy onto itself replaces the metadata and keeps the bytes", API + "API_CopyObject.html")
def copy_onto_itself(s):
    s.do("put", bucket=s.bucket, key="self", file=s.file(b"body"), content_type="text/csv", metadata=METADATA)
    s.do("copy", bucket=s.bucket, key="self", source_key="self",
         replace={"content_type": "text/plain", "metadata": {"new": "yes"}})
    got = s.stored(s.bucket, "self", b"body", content_type="text/plain")
    equal("metadata", got["metadata"], {"new": "yes"})


@step("objects", "Batch delete reports a missing key as deleted", API + "API_DeleteObjects.html")
def delete_many(s):
    names = ["batch/1", "batch/ü 2 & <3>", "batch/missing"]
    for name in names[:2]:
        s.do("put", bucket=s.bucket, key=name, file=s.file(b"body"))
    got = s.do("delete_many", bucket=s.bucket, keys=names)
    equal("deleted", sorted(got["deleted"]), sorted(names))
    for name in names[:2]:
        equal(f"status of {name}", s.plain("HEAD", s.bucket, name)[0], 404)


@step("objects", "Delete removes the object", API + "API_DeleteObject.html")
def delete(s):
    s.do("put", bucket=s.bucket, key="gone", file=s.file(b"body"))
    s.do("delete", bucket=s.bucket, key="gone")
    s.refused("NoSuchKey", 404, "get", bucket=s.bucket, key="gone", file=s.out())


@step("objects", "Deleting a missing key succeeds", API + "API_DeleteObject.html")
def delete_missing(s):
    s.do("delete", bucket=s.bucket, key="never-there")


@step("objects", "A bucket with an object cannot be deleted, an empty one can", API + "API_DeleteBucket.html")
def delete_bucket(s):
    bucket = s.name()
    s.do("create_bucket", bucket=bucket)
    s.do("put", bucket=bucket, key="key", file=s.file(b"body"))
    s.refused("BucketNotEmpty", 409, "delete_bucket", bucket=bucket)
    s.do("delete", bucket=bucket, key="key")
    s.do("delete_bucket", bucket=bucket)
    equal("status of the bucket", s.plain("HEAD", bucket)[0], 404)


# Multipart uploads


@step("application", "A multipart upload of three parts, and its ETag", GUIDE + "mpuoverview.html", needs="multipart")
def multipart(s):
    bodies = [s.random(5 * MIB), s.random(5 * MIB + 3), b"the end"]
    where = {"bucket": s.bucket, "key": "parts"}
    upload = s.do("create_upload", **where, content_type="text/csv", metadata=METADATA)["upload_id"]
    parts = []
    for number, body in enumerate(bodies, 1):
        got = s.do("upload_part", **where, upload_id=upload, part=number, file=s.file(body))
        equal(f"ETag of part {number}", etag(got["etag"]), md5(body))
        parts.append({"part": number, "etag": got["etag"]})
    listed = s.do("list_parts", **where, upload_id=upload)["parts"]
    equal("listed parts", [(part["part"], etag(part["etag"]), part["size"]) for part in listed],
          [(number, md5(body), len(body)) for number, body in enumerate(bodies, 1)])
    expected = md5(b"".join(hashlib.md5(body).digest() for body in bodies)) + "-3"
    done = s.do("complete_upload", **where, upload_id=upload, parts=parts)
    equal("ETag of the answer", etag(done["etag"]), expected)
    got = s.stored(s.bucket, "parts", b"".join(bodies), content_type="text/csv")
    equal("ETag of the object", etag(got["etag"]), expected)
    equal("metadata", got["metadata"], METADATA)


@step("application", "An unfinished upload is listed until it is aborted", API + "API_AbortMultipartUpload.html", needs="multipart")
def multipart_abort(s):
    where = {"bucket": s.bucket, "key": "aborted"}
    upload = s.do("create_upload", **where)["upload_id"]
    part = s.do("upload_part", **where, upload_id=upload, part=1, file=s.file(b"body"))
    open_uploads = lambda: [(one["key"], one["upload_id"]) for one in s.do("list_uploads", bucket=s.bucket)["uploads"]]
    equal("listed", ("aborted", upload) in open_uploads(), True)
    s.do("abort_upload", **where, upload_id=upload)
    equal("listed after the abort", ("aborted", upload) in open_uploads(), False)
    s.refused("NoSuchUpload", 404, "complete_upload", **where, upload_id=upload,
              parts=[{"part": 1, "etag": part["etag"]}])


# Presigned addresses


@step("application", "A presigned GET works for a plain HTTP request", GUIDE + "using-presigned-url.html")
def presigned_get(s):
    key = "presigned/get ü +.csv"
    s.do("put", bucket=s.bucket, key=key, file=s.file(b"a,b"), content_type="text/csv")
    status, headers, body = s.fetch("GET", s.do("presign", method="GET", bucket=s.bucket, key=key, expires=600)["url"])
    equal("status and body", (status, body), (200, b"a,b"))
    equal("content type", headers.get("content-type"), "text/csv")


@step("application", "A presigned PUT stores what a plain HTTP request sends", GUIDE + "PresignedUrlUploadObject.html")
def presigned_put(s):
    key = "presigned/put ü +.bin"
    address = s.do("presign", method="PUT", bucket=s.bucket, key=key, expires=600)["url"]
    status, _, body = s.fetch("PUT", address, b"sent without a client")
    equal("status and body", (status, body), (200, b""))
    s.stored(s.bucket, key, b"sent without a client")


@step("application", "An expired address is refused", API + "sigv4-query-string-auth.html" + RECORDED +
      "test_s3_presigned_url_expired")
def presigned_expired(s):
    s.do("put", bucket=s.bucket, key="expired", file=s.file(b"body"))
    address = s.do("presign", method="GET", bucket=s.bucket, key="expired", expires=1)["url"]
    time.sleep(2.5)
    status, _, body = s.fetch("GET", address)
    equal("status", status, 403)
    equal("code is AccessDenied", b"<Code>AccessDenied</Code>" in body, True)


# Versions, tags and checksums


@step("application", "Old versions stay readable, and a delete marker hides the object", GUIDE + "DeleteMarker.html",
      needs="versions")
def versioning(s):
    bucket, key = s.new_bucket(), "versioned"
    s.do("enable_versioning", bucket=bucket)
    told = [s.do("put", bucket=bucket, key=key, file=s.file(body)).get("version_id") for body in (b"first", b"second")]
    gone = s.do("delete", bucket=bucket, key=key)
    s.refused("NoSuchKey", 404, "get", bucket=bucket, key=key, file=s.out())
    got = s.do("list_versions", bucket=bucket)
    versions, markers = got["versions"], got["markers"]
    equal("versions", [(one["key"], one["latest"]) for one in versions], [(key, False), (key, False)])
    equal("delete markers", [(one["key"], one["latest"]) for one in markers], [(key, True)])
    second, first, marker = (one["version_id"] for one in versions + markers)
    # The MinIO clients and mc do not pass on all that the server says about a write.
    if all(told):
        equal("versions named by the writes, newest first", told[::-1], [second, first])
    if gone:
        equal("answer to the delete", (gone["delete_marker"], gone["version_id"]), (True, marker))
    equal("bytes of the older version", s.read(key, bucket=bucket, version_id=first), b"first")
    s.do("delete", bucket=bucket, key=key, version_id=marker)
    equal("bytes once the marker is gone", s.read(key, bucket=bucket), b"second")


@step("application", "Tags are stored without touching the object", API + "API_PutObjectTagging.html", needs="tags")
def tags(s):
    wanted = {"team": "blue green", "stage": "test+1"}
    s.do("put", bucket=s.bucket, key="tagged", file=s.file(b"body"), content_type="text/csv", metadata=METADATA)
    s.do("put_tags", bucket=s.bucket, key="tagged", tags=wanted)
    equal("tags", s.do("get_tags", bucket=s.bucket, key="tagged")["tags"], wanted)
    got = s.stored(s.bucket, "tagged", b"body", content_type="text/csv")
    equal("metadata", got["metadata"], METADATA)


@step("application", "A wrong checksum is refused and nothing is stored", API + "ErrorResponses.html (BadDigest)" + RECORDED +
      "test_put_object_checksum")
def wrong_checksum(s):
    wrong = base64.b64encode(hashlib.sha256(b"something else").digest()).decode()
    s.refused("BadDigest", 400, "put", bucket=s.bucket, key="wrong", file=s.file(b"body"), checksum_sha256=wrong)
    equal("status of the object", s.plain("HEAD", s.bucket, "wrong")[0], 404)


# The client's own transfer helper, which chooses parts and part copies itself


@step("application", "The client's upload helper", GUIDE + "mpuoverview.html", needs="multipart")
def helper_upload(s):
    body = s.random(LARGE)
    s.do("helper_upload", bucket=s.bucket, key="helper/up", file=s.file(body))
    s.stored(s.bucket, "helper/up", body)


@step("application", "The client's download helper", API + "API_GetObject.html", needs="multipart")
def helper_download(s):
    body, out = s.random(LARGE), s.out()
    s.do("put_file", bucket=s.bucket, key="helper/down", file=s.file(body))
    s.do("helper_download", bucket=s.bucket, key="helper/down", file=out)
    equal("bytes", s.take(out) == body, True)


@step("application", "The client's copy helper", API + "API_UploadPartCopy.html", needs="multipart")
def helper_copy(s):
    body = s.random(LARGE)
    s.do("put_file", bucket=s.bucket, key="helper/from", file=s.file(body))
    s.do("helper_copy", bucket=s.bucket, key="helper/to", source_key="helper/from")
    s.stored(s.bucket, "helper/to", body)


@step("application", "A Parquet file is written, found by pattern and read by range", API + "API_GetObject.html",
      only="table engine", needs="multipart")
def table(s):
    rows = 200_000
    s.do("write_table", bucket=s.bucket, key="tables/one.parquet", rows=rows)
    equal("sum of one column", s.do("read_table", bucket=s.bucket, pattern="tables/*.parquet")["sum"],
          rows * (rows - 1) // 2)


class Story:
    """What the steps use: the client, a folder for bodies, a bucket, and requests made without the client."""

    def __init__(self, client, plain, folder, prefix):
        self.client, self.plain_request, self.folder, self.prefix = client, plain, folder, prefix
        self.count = 0
        self.numbers = random.Random(7)
        self.bucket = self.new_bucket()

    # Names, files and bodies

    def name(self):
        self.count += 1
        return f"{self.prefix}-{self.count}"

    def out(self):
        self.count += 1
        return os.path.join(self.folder, f"file-{self.count}")

    def file(self, body):
        path = self.out()
        with open(path, "wb") as file:
            file.write(body)
        return path

    def folder_of(self, names):
        path = self.out()
        os.mkdir(path)
        for name in names:
            with open(os.path.join(path, name), "w") as file:
                file.write(name)
        return path

    def random(self, size):
        return self.numbers.randbytes(size)

    def new_bucket(self):
        bucket = self.name()
        status = self.plain("PUT", bucket)[0]
        equal("status of a bucket created without the client", status, 200)
        return bucket

    # The client

    def do(self, operation, **values):
        return self.client.call(operation, **values)

    def refused(self, code, status, operation, **values):
        try:
            got = self.client.call(operation, **values)
        except self.client.Refused as refusal:
            if code and not self.client.settings.get("own_errors"):
                equal(f"error code of {operation}", refusal.code, code)
            if refusal.status or not code:
                equal(f"status of {operation}", refusal.status, status)
            return
        raise Mismatch(f"{operation}: expected {code or status}, got success {short(got)}")

    def in_region(self, region):
        return self.client.in_region(region, self)

    def with_client(self, client):
        other = copies.copy(self)
        other.client = client
        return other

    def read(self, key, bucket=None, **values):
        out = self.out()
        self.do("get", bucket=bucket or self.bucket, key=key, file=out, **values)
        return self.take(out)

    def take(self, path):
        with open(path, "rb") as file:
            return file.read()

    def round_trip(self, operation, key, body, **headers):
        """One request: stored as sent, ETag is the MD5, and the client reads back what it wrote."""
        self.do(operation, bucket=self.bucket, key=key, file=self.file(body), **headers)
        got = self.stored(self.bucket, key, body, **headers)
        equal("stored ETag", etag(got["etag"]), md5(body))
        equal("bytes read back", self.read(key) == body, True)
        head = self.do("head", bucket=self.bucket, key=key)
        equal("size", head["size"], len(body))
        for header, value in headers.items():
            equal(header, head[header], value)

    def keys(self, prefix, names):
        for number, name in enumerate(names):
            body = f"body {number}".encode()
            self.do("put", bucket=self.bucket, key=name, file=self.file(body))
            self.stored(self.bucket, name, body)
            equal(f"bytes of {name}", self.read(name), body)
        listed = self.do("list", bucket=self.bucket, prefix=prefix)["keys"]
        equal("listed keys", listed, sorted(names, key=lambda name: name.encode()))
        for name in names:
            self.do("delete", bucket=self.bucket, key=name)
            equal(f"status of {name} after delete", self.plain("HEAD", self.bucket, name)[0], 404)

    # Without the client

    def plain(self, method, bucket, key=""):
        return self.plain_request(method, bucket, key)

    def stored(self, bucket, key, body, **headers):
        """Read the object without the client and compare it with what was sent."""
        status, got, stored = self.plain("GET", bucket, key)
        equal(f"stored status of {key}", status, 200)
        equal(f"stored size of {key}", len(stored), len(body))
        equal(f"stored bytes of {key} are the bytes sent", stored == body, True)
        equal(f"stored content encoding of {key}", got.get("content-encoding"), None)
        for header, value in headers.items():
            equal(f"stored {header}", got.get(header.replace("_", "-")), value)
        start = "x-amz-meta-"
        return {
            "etag": got.get("etag"),
            "metadata": {name[len(start):]: value for name, value in got.items() if name.startswith(start)},
        }

    def fetch(self, method, address, body=None):
        """A plain HTTP request to a presigned address, as a browser or curl sends it."""
        parts = urllib.parse.urlsplit(address)
        equal("scheme of the address", parts.scheme, "http")
        connection = http.client.HTTPConnection("127.0.0.1", parts.port, timeout=30)
        connection.request(method, f"{parts.path}?{parts.query}", body, {"Host": parts.netloc})
        answer = connection.getresponse()
        content = answer.read()
        connection.close()
        return answer.status, {name.lower(): value for name, value in answer.getheaders()}, content
