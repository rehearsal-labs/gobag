import json
import os
import subprocess
from urllib.parse import quote, urlencode

from child import Refused, serve

MC = os.path.abspath("bin/mc") if os.path.exists("bin/mc") else "mc"
ADDRESS, ACCESS, SECRET = (os.environ[name] for name in (
    "AWS_ENDPOINT_URL_S3", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY"))
# `mc alias set` refuses a secret of fewer than eight characters. This variable takes any pair.
os.environ["MC_HOST_story"] = ADDRESS.replace("://", f"://{ACCESS}:{SECRET}@")
# mc puts some S3 errors into its own words.
WORDS = {"does not exist": 404, "is not empty": 409}
NAMES = {"content_type": "Content-Type", "cache_control": "Cache-Control", "content_language": "Content-Language"}


def run(*words, stdin=None):
    done = subprocess.run([MC, *words], stdin=stdin, capture_output=True)
    if done.returncode:
        raise told(done.stderr.decode(errors="replace") + done.stdout.decode(errors="replace"))
    return done.stdout


def told(text):
    for words, status in WORDS.items():
        if words in text:
            return Refused(None, status, text)
    for line in text.splitlines():
        try:
            error = json.loads(line)["error"]["cause"]["error"]
            return Refused(error["Code"], None, text)
        except (ValueError, KeyError, TypeError):
            continue
    return RuntimeError(text)


def lines(*words, stdin=None):
    """mc writes one JSON object per line, and it may report an error in one of them and still exit with 0."""
    got = [json.loads(line) for line in run("--json", *words, stdin=stdin).splitlines()]
    for one in got:
        if one.get("status") == "error":
            raise told(json.dumps(one))
    return got


def at(bucket, key=None):
    return f"story/{bucket}" if key is None else f"story/{bucket}/{key}"


class Mc:
    def version(self):
        return {"version": " ".join(run("--version").decode().split()[0:3:2])}

    def check_server(self):
        """`mc alias set` asks for a random bucket and accepts only the right error."""
        pair = (ACCESS, SECRET) if len(SECRET) >= 8 else ("another-key", "another-secret")
        run("alias", "set", "checked", ADDRESS, *pair)

    def create_bucket(self, bucket):
        lines("mb", f"--region={os.environ['AWS_REGION']}", at(bucket))

    def head_bucket(self, bucket):
        lines("stat", at(bucket))

    def list_buckets(self):
        return {"buckets": [one["key"].rstrip("/") for one in lines("ls", "story")]}

    def bucket_location(self, bucket):
        return {"region": lines("stat", at(bucket))[0]["location"]}

    def delete_bucket(self, bucket):
        lines("rb", at(bucket))

    def attributes(self, metadata=None, **headers):
        pairs = {**{NAMES[name]: value for name, value in headers.items()}, **(metadata or {})}
        return ["--attr", ";".join(f"{name}={value}" for name, value in pairs.items())] if pairs else []

    def put(self, bucket, key, file, content_disposition=None, options=(), **headers):
        # --attr splits its value at each semicolon, so this header goes another way.
        extra = ["--custom-header", f"Content-Disposition:{content_disposition}"] if content_disposition else []
        lines("cp", *options, *self.attributes(**headers), *extra, file, at(bucket, key))

    def put_file(self, **values):
        self.put(**values, options=["--disable-multipart"])

    def put_stream(self, bucket, key, file):
        with subprocess.Popen(["cat", file], stdout=subprocess.PIPE) as cat:
            run("pipe", at(bucket, key), stdin=cat.stdout)

    def put_many(self, bucket, prefix, folder):
        lines("cp", "--recursive", f"{folder}/", at(bucket, prefix))

    def get(self, bucket, key, file, range=None, version_id=None):
        options = [f"--tail={range.split('-')[1]}"] if range else []
        options += [f"--version-id={version_id}"] if version_id else []
        with open(file, "wb") as out:
            out.write(run("--json", "cat", *options, at(bucket, key)))

    def head(self, bucket, key):
        got = lines("stat", at(bucket, key))[0]
        headers = {name.lower(): value for name, value in got.get("metadata", {}).items()}
        known = {name: headers.get(theirs.lower()) for name, theirs in NAMES.items()}
        metadata = {name.removeprefix("x-amz-meta-"): value for name, value in headers.items()}
        return {**known, "content_disposition": headers.get("content-disposition"), "metadata": metadata,
                "size": got["size"], "etag": got["etag"], "last_modified": got["lastModified"]}

    def list(self, bucket, prefix="", delimiter="", page_size=None):
        got = lines("ls", *([] if delimiter else ["--recursive"]), at(bucket, prefix))
        name = lambda kind: [prefix + one["key"] for one in got if one["type"] == kind]
        return {"keys": name("file"), "prefixes": name("folder")}

    def copy(self, bucket, key, source_key, replace=None):
        lines("cp", *self.attributes(**(replace or {})), at(bucket, source_key), at(bucket, key))

    def delete(self, bucket, key, version_id=None):
        lines("rm", *([f"--version-id={version_id}"] if version_id else []), at(bucket, key))

    def presign(self, method, bucket, key, expires):
        return {"url": lines("share", "download", f"--expire={expires}s", at(bucket, key))[0]["share"]}

    def enable_versioning(self, bucket):
        lines("version", "enable", at(bucket))

    def list_versions(self, bucket):
        got = lines("ls", "--versions", at(bucket))
        # mc numbers the versions of a key, the newest with the highest number, and drops what S3 says about it.
        told = lambda marker: [{"key": one["key"], "version_id": one["versionId"], "latest": one is got[0]}
                               for one in got if bool(one.get("isDeleteMarker")) == marker]
        return {"versions": told(False), "markers": told(True)}

    def put_tags(self, bucket, key, tags):
        lines("tag", "set", at(bucket, key), urlencode(tags, quote_via=quote))

    def get_tags(self, bucket, key):
        return {"tags": lines("tag", "list", at(bucket, key))[0]["tagset"]}

    def helper_upload(self, bucket, key, file):
        self.put(bucket, key, file)

    def helper_download(self, bucket, key, file):
        lines("cp", at(bucket, key), file)

    def helper_copy(self, bucket, key, source_key):
        self.copy(bucket, key, source_key)


serve(Mc())
