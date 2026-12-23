import json
import os
import re
import subprocess

from child import Refused, serve

RCLONE = os.path.abspath("bin/rclone") if os.path.exists("bin/rclone") else "rclone"
HEADERS = {"content_type": "content-type", "cache_control": "cache-control",
           "content_disposition": "content-disposition", "content_language": "content-language"}


def run(*words, stdin=None):
    done = subprocess.run([RCLONE, "--retries=1", *words], stdin=stdin, capture_output=True)
    if not done.returncode:
        return done.stdout
    error = done.stderr.decode(errors="replace").strip()
    if found := re.search(r"StatusCode: (\d+).*api error (\w+)", error):
        raise Refused(found[2], int(found[1]), error)
    if "not found" in error:
        raise Refused(None, 404, error)
    raise RuntimeError(error)


def at(bucket, key=""):
    return f"story:{bucket}/{key}"


def listed(*words):
    return json.loads(run("lsjson", *words))


class Rclone:
    def version(self):
        return {"version": run("version").decode().splitlines()[0]}

    def create_bucket(self, bucket):
        run("mkdir", at(bucket))

    def head_bucket(self, bucket):
        listed(at(bucket))

    def list_buckets(self):
        return {"buckets": [one["Name"] for one in listed("story:")]}

    def delete_bucket(self, bucket):
        run("rmdir", at(bucket))

    def attributes(self, metadata=None, **headers):
        pairs = {**{HEADERS[name]: value for name, value in headers.items()}, **(metadata or {})}
        return ["--metadata", *[f"--metadata-set={name}={value}" for name, value in pairs.items()]]

    def put(self, bucket, key, file, metadata=None, **headers):
        run("copyto", *self.attributes(metadata, **headers), file, at(bucket, key))

    put_file = put

    def put_stream(self, bucket, key, file):
        with subprocess.Popen(["cat", file], stdout=subprocess.PIPE) as cat:
            run("rcat", at(bucket, key), stdin=cat.stdout)

    def put_many(self, bucket, prefix, folder):
        run("copy", folder, at(bucket, prefix))

    def get(self, bucket, key, file, range=None):
        if not range:
            run("copyto", at(bucket, key), file)
            if not os.path.exists(file):  # rclone takes a missing object for an empty folder.
                raise Refused(None, 404, "nothing was copied")
            return
        first, last = range.removeprefix("bytes=").split("-")
        options = [f"--offset={first}", f"--count={int(last) - int(first) + 1}"] if first else [f"--tail={last}"]
        with open(file, "wb") as out:
            out.write(run("cat", *options, at(bucket, key)))

    def head(self, bucket, key):
        got = listed("--stat", "--metadata", "--hash", at(bucket, key))
        if got["IsDir"]:
            raise Refused(None, 404, "rclone takes a missing object for a folder")
        known = {name: got["Metadata"].get(theirs) for name, theirs in HEADERS.items()}
        return {**known, "metadata": got["Metadata"], "size": got["Size"], "etag": got.get("Hashes", {}).get("md5"),
                "last_modified": got["ModTime"]}

    def list(self, bucket, prefix="", delimiter="", page_size=None):
        got = listed(*([] if delimiter else ["--recursive"]), *([f"--s3-list-chunk={page_size}"] if page_size else []),
                     at(bucket, prefix))
        name = lambda folder: sorted(prefix + one["Path"] for one in got if one["IsDir"] == folder)
        return {"keys": name(False), "prefixes": [f"{one}/" for one in name(True)]}

    def copy(self, bucket, key, source_key, replace=None):
        run("copyto", *self.attributes(**(replace or {})), at(bucket, source_key), at(bucket, key))

    def delete(self, bucket, key):
        run("deletefile", at(bucket, key))

    def presign(self, method, bucket, key, expires):
        return {"url": run("link", f"--expire={expires}s", at(bucket, key)).decode().strip()}

    def helper_upload(self, bucket, key, file):
        run("copyto", file, at(bucket, key))

    def helper_download(self, bucket, key, file):
        run("copyto", at(bucket, key), file)

    def helper_copy(self, bucket, key, source_key):
        run("copyto", at(bucket, source_key), at(bucket, key))


serve(Rclone())
