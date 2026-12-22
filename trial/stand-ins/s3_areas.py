# A pytest plugin for ceph/s3-tests: records each test with the area of S3 it is about.
import os
import re

MARKERS = [
    'versioning', 'object_lock', 'bucket_policy', 'object_ownership', 'bucket_encryption', 'sse_s3', 'encryption',
    'tagging', 'lifecycle', 'conditional_write', 'checksum', 'appendobject', 'storage_class', 'list_objects_v2', 'copy',
]
NAMES = [
    ('multipart upload', 'multipart'), ('versioning', 'version'), ('browser form upload', 'post_object'),
    ('access control lists', 'acl|grant|access_bucket|_anon|_auth|public'), ('CORS', 'cors'), ('object lock', 'object_lock|retention|legal'),
    ('tagging', 'tag'), ('bucket policy', 'policy'), ('listing', 'list'), ('ranges', 'range'), ('copy', 'copy'),
    ('presigned addresses', 'raw|presigned|expire'), ('conditional requests', 'ifmatch|ifnone|ifmod|ifunmod|conditional|if_'),
    ('bucket names and creation', 'bucket_create|bucket_head|bucket_delete|bucket_notexist|bucket_recreate|bucket_naming'),
]


def area(item):
    for marker in MARKERS:
        if item.get_closest_marker(marker):
            return marker.replace('_', ' ')
    return next((name for name, pattern in NAMES if re.search(pattern, item.name)), 'objects and headers')


def pytest_configure():
    # A locked object that one test leaves behind must not stop the tests after it from starting.
    import s3tests.functional as functional
    clean = functional.nuke_prefixed_buckets

    def clean_what_can_be_cleaned(*args, **options):
        try:
            clean(*args, **options)
        except Exception as error:
            print(f'cleanup: {error}')

    functional.nuke_prefixed_buckets = clean_what_can_be_cleaned


def pytest_runtest_makereport(item, call):
    done = call.when == 'call' or (call.when == 'setup' and call.excinfo)
    if not done:
        return
    error = call.excinfo
    result = 'passed' if not error else 'skipped' if error.typename == 'Skipped' else 'hung' if 'Timeout' in str(error.value) else 'failed'
    with open(os.path.join(os.environ['OUT'], 'stand-ins.txt'), 'a') as out:
        out.write(f"s3-tests/{area(item).replace(' ', '-')} {os.environ['SIDE']} {result} {call.duration:.0f} {item.name}\n")
    if error and result != 'skipped':
        with open(os.path.join(os.environ['OUT'], f"s3-tests-{os.environ['SIDE']}-errors.txt"), 'a') as out:
            message = str(error.value).replace('\n', ' ')[:300]
            out.write(f'{item.name}\t{error.typename}\t{message}\n')
