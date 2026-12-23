"""What only AWS can answer. The judge asks these whenever it saves responses, and it judges nothing here.

Every docstring says what is known so far. An answer goes into the level lists or the corrections, with its record.
"""

import requests
from botocore.auth import S3SigV4QueryAuth
from botocore.credentials import Credentials
from botocore.exceptions import ClientError
from judge_records import client, keys, signed

s3 = client('s3')


def ask(call, **options):
    try:
        return call(**options)
    except ClientError:
        return None


def address_to_write(bucket):
    return s3.generate_presigned_url('put_object', Params={'Bucket': bucket, 'Key': 'key'})


def upload(bucket, key, **options):
    """A multipart upload with one part, ready to be completed."""
    made = s3.create_multipart_upload(Bucket=bucket, Key=key, **options)['UploadId']
    part = s3.upload_part(Bucket=bucket, Key=key, UploadId=made, PartNumber=1, Body=b'part', **options)
    fields = ('ETag', *(name for name in part if name.startswith('Checksum') and name != 'ChecksumType'))
    return {'Bucket': bucket, 'Key': key, 'UploadId': made, 'MultipartUpload': {'Parts': [{'PartNumber': 1, **{name: part[name] for name in fields}}]}}


def test_prefix_of_list_objects(s3_bucket):
    """With encoding-type=url, does ListObjects encode Prefix? AWS documents it for ListObjectsV2, and its recorded answer
    of ListObjectVersions has it. botocore decodes the other fields of ListObjects but not this one, and the counted test
    test_bucket_list_prefix_unreadable expects it plain. AWS's emulator encodes it."""
    signed('GET', f'/{s3_bucket}?encoding-type=url&prefix=b%20c%2F')


def test_presigned_for_zero_seconds(s3_bucket):
    """What does X-Amz-Expires=0 answer? AWS documents a minimum of 1 second. The counted test
    test_object_raw_get_x_amz_expires_out_range_zero expects 403, as AWS's emulator answers."""
    s3.put_object(Bucket=s3_bucket, Key='key')
    signed('GET', f'/{s3_bucket}/key', signer=S3SigV4QueryAuth(Credentials(*keys), 's3', 'us-east-1', expires=0))


def test_if_match_star(s3_bucket):
    """What does If-Match: * answer? LocalStack recorded 501 for PutObject and CopyObject in February 2026. AWS's emulator of
    October 2026 answers 412 when the object exists and 404 when not. Nothing is recorded for CompleteMultipartUpload."""
    s3.put_object(Bucket=s3_bucket, Key='there')
    for key in 'there', 'missing':
        ask(s3.put_object, Bucket=s3_bucket, Key=key, IfMatch='*')
        ask(s3.copy_object, Bucket=s3_bucket, Key=key, CopySource=f'{s3_bucket}/there', MetadataDirective='REPLACE', IfMatch='*')
        ask(s3.complete_multipart_upload, **upload(s3_bucket, key), IfMatch='*')


def test_complete_twice(s3_bucket):
    """Does a second CompleteMultipartUpload succeed? AWS documents NoSuchUpload for a completed upload, and its emulator
    answers that. The counted tests test_multipart_upload, test_multipart_upload_small and
    test_multipart_reupload_checksum_and_etag expect success."""
    finished = upload(s3_bucket, 'key')
    s3.complete_multipart_upload(**finished)
    ask(s3.complete_multipart_upload, **finished)


def test_write_during_an_upload(s3_bucket):
    """In a bucket without versioning, which object is current when a plain write lands between the start of a multipart
    upload and its completion? AWS's guide says only that the other request might take precedence. Our server lets the
    completed upload win."""
    finished = upload(s3_bucket, 'key')
    s3.put_object(Bucket=s3_bucket, Key='key', Body=b'plain')
    s3.complete_multipart_upload(**finished)
    s3.get_object(Bucket=s3_bucket, Key='key')


def test_unknown_expectation(s3_bucket):
    """What does an Expect header other than 100-continue answer? Two tests of the Objects level wait for this."""
    requests.put(address_to_write(s3_bucket), data=b'body', headers={'Expect': '200-ok'})


def test_checksum_in_a_browser_form(s3_bucket):
    """Does a browser form accept a checksum field, and how does it refuse a wrong one? test_post_object_upload_checksum
    waits for this."""
    for checksum in 'ungWv48Bz+pBQUDeXa4iI7ADYaOWF3qctBD/YfIAFa0=', 'AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=':
        fields = {'x-amz-checksum-algorithm': 'SHA256', 'x-amz-checksum-sha256': checksum}
        form = s3.generate_presigned_post(s3_bucket, 'key', Fields=fields, Conditions=[{name: value} for name, value in fields.items()])
        requests.post(form['url'], data=form['fields'], files={'file': b'abc'})


def test_policy_condition_on_a_field_that_is_not_sent(s3_bucket):
    """Does a browser form fail when its policy has a starts-with condition, with an empty value, on a field that the form
    does not send? A user quoted a 403 for the field utf8 in 2017. The counted test
    test_sse_s3_default_post_object_authenticated_request expected success for the encryption field."""
    for field in 'x-amz-server-side-encryption', 'x-amz-meta-note':
        form = s3.generate_presigned_post(s3_bucket, 'key', Conditions=[['starts-with', f'${field}', '']])
        requests.post(form['url'], data=form['fields'], files={'file': b'abc'})


def test_malformed_checksum_of_the_whole_object(s3_bucket):
    """What does CompleteMultipartUpload answer to a whole-object checksum that is no checksum? A wrong one is BadDigest."""
    ask(s3.complete_multipart_upload, **upload(s3_bucket, 'key', ChecksumAlgorithm='SHA256'), ChecksumSHA256='bad')


def test_body_in_chunks_without_a_length(s3_bucket):
    """Is it still 501 NotImplemented with Transfer-Encoding in Header, as test_object_write_with_chunked_transfer_encoding
    expects? The evidence is an answer that a user of an AWS SDK logged in 2022. AWS's emulator accepts such a body."""
    requests.put(address_to_write(s3_bucket), data=iter([b'body']))
