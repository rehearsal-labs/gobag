import json
import os
import re
import subprocess

from child import Refused, serve

# The pinned copy in this folder, or the one on the PATH.
AWS = os.path.abspath("bin/aws") if os.path.exists("bin/aws") else "aws"
FIELDS = {
    "content_type": "ContentType", "cache_control": "CacheControl", "content_disposition": "ContentDisposition",
    "content_language": "ContentLanguage", "metadata": "Metadata",
}


def run(*words, stdin=None):
    done = subprocess.run([AWS, *words], stdin=stdin, capture_output=True, text=True)
    if done.returncode == 0:
        return done.stdout
    error = done.stderr.strip()
    if found := re.search(r"An error occurred \((\w+)\)", error):
        code = found[1]
        raise Refused(None if code.isdigit() else code, int(code) if code.isdigit() else None, error)
    raise RuntimeError(error)


def flags(values):
    """content_type="a" becomes --content-type=a, so that a value may start with a dash."""
    words = {name.replace("_", "-"): value for name, value in values.items() if value not in (None, "")}
    return [f"--{name}={json.dumps(value) if isinstance(value, (dict, list)) else value}" for name, value in words.items()]


def api(command, **values):
    out = run("s3api", command, "--output=json", *flags(values))
    return json.loads(out) if out.strip() else {}


class AwsCli:
    def version(self):
        return {"version": run("--version").split()[0].replace("/", " ")}

    def create_bucket(self, bucket):
        region = os.environ["AWS_REGION"]
        elsewhere = {} if region == "us-east-1" else {"create_bucket_configuration": {"LocationConstraint": region}}
        api("create-bucket", bucket=bucket, **elsewhere)

    def head_bucket(self, bucket):
        api("head-bucket", bucket=bucket)

    def list_buckets(self):
        return {"buckets": [bucket["Name"] for bucket in api("list-buckets")["Buckets"]]}

    def bucket_location(self, bucket):
        return {"region": api("get-bucket-location", bucket=bucket)["LocationConstraint"]}

    def delete_bucket(self, bucket):
        api("delete-bucket", bucket=bucket)

    def put(self, bucket, key, file, **headers):
        got = api("put-object", bucket=bucket, key=key, body=file, **headers)
        return {"etag": got["ETag"], "version_id": got.get("VersionId")}

    put_file = put

    def put_stream(self, bucket, key, file):
        with subprocess.Popen(["cat", file], stdout=subprocess.PIPE) as cat:
            run("s3", "cp", "-", f"s3://{bucket}/{key}", stdin=cat.stdout)

    def put_many(self, bucket, prefix, folder):
        run("s3", "cp", "--recursive", "--only-show-errors", folder, f"s3://{bucket}/{prefix}")

    def get(self, bucket, key, file, **headers):
        run("s3api", "get-object", *flags({"bucket": bucket, "key": key, **headers}), file)

    def head(self, bucket, key):
        got = api("head-object", bucket=bucket, key=key)
        known = {name: got.get(theirs) for name, theirs in FIELDS.items()}
        return {**known, "size": got["ContentLength"], "etag": got["ETag"], "last_modified": got["LastModified"]}

    def list(self, bucket, prefix="", delimiter="", page_size=None):
        got = api("list-objects-v2", bucket=bucket, prefix=prefix, delimiter=delimiter, page_size=page_size)
        return {"keys": [one["Key"] for one in got.get("Contents") or []],
                "prefixes": [one["Prefix"] for one in got.get("CommonPrefixes") or []]}

    def copy(self, bucket, key, source_key, replace=None):
        new = {"metadata_directive": "REPLACE", **replace} if replace else {}
        api("copy-object", bucket=bucket, key=key, copy_source=f"{bucket}/{source_key}", **new)

    def delete(self, bucket, key, version_id=None):
        got = api("delete-object", bucket=bucket, key=key, version_id=version_id)
        return {"delete_marker": got.get("DeleteMarker"), "version_id": got.get("VersionId")}

    def delete_many(self, bucket, keys):
        got = api("delete-objects", bucket=bucket, delete={"Objects": [{"Key": key} for key in keys]})
        return {"deleted": [one["Key"] for one in got.get("Deleted", [])]}

    def create_upload(self, bucket, key, **headers):
        return {"upload_id": api("create-multipart-upload", bucket=bucket, key=key, **headers)["UploadId"]}

    def upload_part(self, bucket, key, upload_id, part, file):
        got = api("upload-part", bucket=bucket, key=key, upload_id=upload_id, part_number=part, body=file)
        return {"etag": got["ETag"]}

    def list_parts(self, bucket, key, upload_id):
        got = api("list-parts", bucket=bucket, key=key, upload_id=upload_id)
        return {"parts": [{"part": one["PartNumber"], "etag": one["ETag"], "size": one["Size"]} for one in got["Parts"]]}

    def complete_upload(self, bucket, key, upload_id, parts):
        done = {"Parts": [{"PartNumber": one["part"], "ETag": one["etag"]} for one in parts]}
        got = api("complete-multipart-upload", bucket=bucket, key=key, upload_id=upload_id, multipart_upload=done)
        return {"etag": got["ETag"]}

    def abort_upload(self, bucket, key, upload_id):
        api("abort-multipart-upload", bucket=bucket, key=key, upload_id=upload_id)

    def list_uploads(self, bucket):
        got = api("list-multipart-uploads", bucket=bucket)
        return {"uploads": [{"key": one["Key"], "upload_id": one["UploadId"]} for one in got.get("Uploads") or []]}

    def presign(self, method, bucket, key, expires):
        return {"url": run("s3", "presign", f"s3://{bucket}/{key}", f"--expires-in={expires}").strip()}

    def enable_versioning(self, bucket):
        api("put-bucket-versioning", bucket=bucket, versioning_configuration={"Status": "Enabled"})

    def list_versions(self, bucket):
        got = api("list-object-versions", bucket=bucket)
        told = lambda name: [{"key": one["Key"], "version_id": one["VersionId"], "latest": one["IsLatest"]}
                             for one in got.get(name) or []]
        return {"versions": told("Versions"), "markers": told("DeleteMarkers")}

    def put_tags(self, bucket, key, tags):
        pairs = [{"Key": name, "Value": value} for name, value in tags.items()]
        api("put-object-tagging", bucket=bucket, key=key, tagging={"TagSet": pairs})

    def get_tags(self, bucket, key):
        got = api("get-object-tagging", bucket=bucket, key=key)
        return {"tags": {one["Key"]: one["Value"] for one in got["TagSet"]}}

    def helper_upload(self, bucket, key, file):
        run("s3", "cp", "--only-show-errors", file, f"s3://{bucket}/{key}")

    def helper_download(self, bucket, key, file):
        run("s3", "cp", "--only-show-errors", f"s3://{bucket}/{key}", file)

    def helper_copy(self, bucket, key, source_key):
        run("s3", "cp", "--only-show-errors", f"s3://{bucket}/{source_key}", f"s3://{bucket}/{key}")


serve(AwsCli())
