import os
from concurrent.futures import ThreadPoolExecutor

import boto3
from child import Refused, contents, files_in, serve, stream
from botocore.exceptions import ClientError

HEADERS = {
    "content_type": "ContentType", "cache_control": "CacheControl", "content_disposition": "ContentDisposition",
    "content_language": "ContentLanguage", "metadata": "Metadata", "if_none_match": "IfNoneMatch",
    "if_match": "IfMatch", "range": "Range", "version_id": "VersionId", "checksum_sha256": "ChecksumSHA256",
}


def named(values):
    return {HEADERS[name]: value for name, value in values.items()}


class Boto3:
    def __init__(self):
        self.s3 = boto3.client("s3")

    def __getattribute__(self, name):
        found = object.__getattribute__(self, name)
        return refusing(found) if callable(found) and name != "s3" else found

    def version(self):
        return {"version": f"boto3 {boto3.__version__}"}

    def create_bucket(self, bucket):
        region = self.s3.meta.region_name
        elsewhere = {"CreateBucketConfiguration": {"LocationConstraint": region}}
        self.s3.create_bucket(Bucket=bucket, **(elsewhere if region not in (None, "aws-global", "us-east-1") else {}))

    def head_bucket(self, bucket):
        self.s3.head_bucket(Bucket=bucket)

    def list_buckets(self):
        return {"buckets": [bucket["Name"] for bucket in self.s3.list_buckets()["Buckets"]]}

    def bucket_location(self, bucket):
        return {"region": self.s3.get_bucket_location(Bucket=bucket)["LocationConstraint"]}

    def delete_bucket(self, bucket):
        self.s3.delete_bucket(Bucket=bucket)

    def put(self, bucket, key, file, **headers):
        got = self.s3.put_object(Bucket=bucket, Key=key, Body=contents(file), **named(headers))
        return {"etag": got["ETag"], "version_id": got.get("VersionId")}

    def put_file(self, bucket, key, file, **headers):
        with open(file, "rb") as body:
            self.s3.put_object(Bucket=bucket, Key=key, Body=body, **named(headers))

    def put_stream(self, bucket, key, file):
        self.s3.upload_fileobj(stream(file), bucket, key)

    def put_many(self, bucket, prefix, folder):
        with ThreadPoolExecutor(8) as pool:
            list(pool.map(lambda one: self.s3.upload_file(one[1], bucket, prefix + one[0]), files_in(folder)))

    def get(self, bucket, key, file, **headers):
        got = self.s3.get_object(Bucket=bucket, Key=key, **named(headers))
        with open(file, "wb") as out:
            for part in got["Body"].iter_chunks(1 << 20):
                out.write(part)

    def head(self, bucket, key):
        got = self.s3.head_object(Bucket=bucket, Key=key)
        known = {name: got.get(theirs) for name, theirs in HEADERS.items()}
        return {**known, "size": got["ContentLength"], "etag": got["ETag"], "last_modified": str(got["LastModified"])}

    def list(self, bucket, prefix="", delimiter="", page_size=None):
        size = {"PaginationConfig": {"PageSize": page_size}} if page_size else {}
        pages = self.s3.get_paginator("list_objects_v2").paginate(Bucket=bucket, Prefix=prefix, Delimiter=delimiter, **size)
        keys, prefixes = [], []
        for page in pages:
            keys += [one["Key"] for one in page.get("Contents", [])]
            prefixes += [one["Prefix"] for one in page.get("CommonPrefixes", [])]
        return {"keys": keys, "prefixes": prefixes}

    def copy(self, bucket, key, source_key, replace=None):
        new = {"MetadataDirective": "REPLACE", **named(replace)} if replace else {}
        self.s3.copy_object(Bucket=bucket, Key=key, CopySource={"Bucket": bucket, "Key": source_key}, **new)

    def delete(self, bucket, key, **version):
        got = self.s3.delete_object(Bucket=bucket, Key=key, **named(version))
        return {"delete_marker": got.get("DeleteMarker"), "version_id": got.get("VersionId")}

    def delete_many(self, bucket, keys):
        got = self.s3.delete_objects(Bucket=bucket, Delete={"Objects": [{"Key": key} for key in keys]})
        return {"deleted": [one["Key"] for one in got.get("Deleted", [])]}

    def create_upload(self, bucket, key, **headers):
        return {"upload_id": self.s3.create_multipart_upload(Bucket=bucket, Key=key, **named(headers))["UploadId"]}

    def upload_part(self, bucket, key, upload_id, part, file):
        got = self.s3.upload_part(Bucket=bucket, Key=key, UploadId=upload_id, PartNumber=part, Body=contents(file))
        return {"etag": got["ETag"]}

    def list_parts(self, bucket, key, upload_id):
        got = self.s3.list_parts(Bucket=bucket, Key=key, UploadId=upload_id)
        return {"parts": [{"part": one["PartNumber"], "etag": one["ETag"], "size": one["Size"]} for one in got["Parts"]]}

    def complete_upload(self, bucket, key, upload_id, parts):
        done = {"Parts": [{"PartNumber": one["part"], "ETag": one["etag"]} for one in parts]}
        got = self.s3.complete_multipart_upload(Bucket=bucket, Key=key, UploadId=upload_id, MultipartUpload=done)
        return {"etag": got["ETag"]}

    def abort_upload(self, bucket, key, upload_id):
        self.s3.abort_multipart_upload(Bucket=bucket, Key=key, UploadId=upload_id)

    def list_uploads(self, bucket):
        got = self.s3.list_multipart_uploads(Bucket=bucket)
        return {"uploads": [{"key": one["Key"], "upload_id": one["UploadId"]} for one in got.get("Uploads", [])]}

    def presign(self, method, bucket, key, expires):
        operation = {"GET": "get_object", "PUT": "put_object"}[method]
        return {"url": self.s3.generate_presigned_url(operation, {"Bucket": bucket, "Key": key}, expires)}

    def enable_versioning(self, bucket):
        self.s3.put_bucket_versioning(Bucket=bucket, VersioningConfiguration={"Status": "Enabled"})

    def list_versions(self, bucket):
        got = self.s3.list_object_versions(Bucket=bucket)
        told = lambda name: [{"key": one["Key"], "version_id": one["VersionId"], "latest": one["IsLatest"]}
                             for one in got.get(name, [])]
        return {"versions": told("Versions"), "markers": told("DeleteMarkers")}

    def put_tags(self, bucket, key, tags):
        pairs = [{"Key": name, "Value": value} for name, value in tags.items()]
        self.s3.put_object_tagging(Bucket=bucket, Key=key, Tagging={"TagSet": pairs})

    def get_tags(self, bucket, key):
        got = self.s3.get_object_tagging(Bucket=bucket, Key=key)
        return {"tags": {one["Key"]: one["Value"] for one in got["TagSet"]}}

    def helper_upload(self, bucket, key, file):
        self.s3.upload_file(file, bucket, key)

    def helper_download(self, bucket, key, file):
        self.s3.download_file(bucket, key, file)

    def helper_copy(self, bucket, key, source_key):
        self.s3.copy({"Bucket": bucket, "Key": source_key}, bucket, key)


def refusing(method):
    def call(*args, **values):
        try:
            return method(*args, **values)
        except ClientError as problem:
            error, status = problem.response["Error"], problem.response["ResponseMetadata"]["HTTPStatusCode"]
            raise Refused(error["Code"], status, error.get("Message")) from None

    return call


serve(Boto3())
