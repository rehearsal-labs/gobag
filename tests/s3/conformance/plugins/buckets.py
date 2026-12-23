"""Empties buckets after a test. The clean-up of the ceph suite sends a header that AWS refuses for a bucket without locks."""

import datetime
import time

from botocore.exceptions import ClientError


def versions(s3, bucket):
    for page in s3.get_paginator('list_object_versions').paginate(Bucket=bucket):
        found = page.get('Versions', []) + page.get('DeleteMarkers', [])
        if found:
            yield [{'Key': version['Key'], 'VersionId': version['VersionId']} for version in found]


def release(s3, version):
    """Ends the legal hold of a version and returns when its retention ends."""
    try:
        s3.put_object_legal_hold(**version, LegalHold={'Status': 'OFF'})
        return s3.get_object_retention(**version)['Retention']['RetainUntilDate']
    except ClientError:
        return datetime.datetime.min.replace(tzinfo=datetime.timezone.utc)


def empty(s3, bucket):
    try:
        s3.get_object_lock_configuration(Bucket=bucket)
        locks = {'BypassGovernanceRetention': True}
    except ClientError:
        locks = {}
    held = []
    for batch in versions(s3, bucket):
        answer = s3.delete_objects(Bucket=bucket, Delete={'Objects': batch, 'Quiet': True}, **locks)
        held += [{'Bucket': bucket, 'Key': error['Key'], 'VersionId': error['VersionId']} for error in answer.get('Errors', [])]
    if locks and held:
        ends = max(release(s3, version) for version in held)
        seconds = (ends - datetime.datetime.now(datetime.timezone.utc)).total_seconds()
        # Some tests lock an object for a few seconds in a way that nobody can bypass.
        if 0 < seconds < 60:
            time.sleep(seconds)
        for batch in versions(s3, bucket):
            s3.delete_objects(Bucket=bucket, Delete={'Objects': batch, 'Quiet': True}, **locks)


def remove(s3, bucket):
    empty(s3, bucket)
    s3.delete_bucket(Bucket=bucket)


def allow_customer_keys(s3, bucket):
    """Since April 2026 a new AWS bucket refuses encryption with the customer's keys (SSE-C)."""
    rule = {'ApplyServerSideEncryptionByDefault': {'SSEAlgorithm': 'AES256'}, 'BlockedEncryptionTypes': {'EncryptionType': ['NONE']}}
    s3.put_bucket_encryption(Bucket=bucket, ServerSideEncryptionConfiguration={'Rules': [rule]})
