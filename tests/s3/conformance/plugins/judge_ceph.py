"""Points ceph/s3-tests at the server under judgement. The keys come from the environment and are never written to disk."""

import os
from urllib.parse import urlsplit

import boto3
import s3tests.functional as suite
from buckets import remove

endpoint = urlsplit(os.environ['JUDGE_ENDPOINT'])
keys = os.environ['JUDGE_ACCESS_KEY'], os.environ['JUDGE_SECRET_KEY']
# The suite knows several users. A server without accounts gets the same key pair for all of them.
second_keys = os.environ.get('JUDGE_SECOND_ACCESS_KEY', keys[0]), os.environ.get('JUDGE_SECOND_SECRET_KEY', keys[1])
read_sample = suite.configure
stuck = set()


def sort_tags(parsed, **ignored):
    """AWS returns the tags of an object in no particular order, and the suite compares them in the order of their names."""
    parsed.get('TagSet', []).sort(key=lambda tag: tag['Key'])


# Every client that the suite makes copies the handlers of this session.
boto3.setup_default_session()
boto3.DEFAULT_SESSION.events.register('after-call.s3.GetObjectTagging', sort_tags)


def configure():
    read_sample()
    config = suite.config
    config.default_host = endpoint.hostname
    config.default_port = endpoint.port or {'http': 80, 'https': 443}[endpoint.scheme]
    config.default_is_secure = config.default_ssl_verify = endpoint.scheme == 'https'
    config.default_endpoint = f'{endpoint.scheme}://{endpoint.hostname}:{config.default_port}'
    config.main_access_key, config.main_secret_key = keys
    for role in 'alt', 'tenant', 'iam', 'iam_root', 'iam_alt_root':
        setattr(config, f'{role}_access_key', second_keys[0])
        setattr(config, f'{role}_secret_key', second_keys[1])
    config.main_kms_keyid = os.environ.get('JUDGE_KMS_KEY', config.main_kms_keyid)
    config.main_kms_keyid2 = os.environ.get('JUDGE_SECOND_KMS_KEY', config.main_kms_keyid2)
    suite.prefix = suite.choose_bucket_prefix('judge-{random}-')
    for role, client in ('main', suite.get_client()), ('alt', suite.get_alt_client()):
        owner = client.list_buckets().get('Owner', {})
        setattr(config, f'{role}_user_id', owner.get('ID', ''))
        setattr(config, f'{role}_display_name', owner.get('DisplayName', ''))


def clean_up():
    """Removes the buckets of a test. A bucket that cannot be removed must not fail the tests after it."""
    for client in {keys: suite.get_client(), second_keys: suite.get_alt_client()}.values():
        try:
            buckets = suite.get_buckets_list(client)
        except Exception as error:
            print('Could not list the buckets for the clean-up:', error)
            continue
        for bucket in buckets:
            if bucket not in stuck:
                try:
                    remove(client, bucket)
                except Exception as error:
                    stuck.add(bucket)
                    print('Left behind:', bucket, error)


suite.configure = configure
suite.setup = lambda: None
suite.teardown = clean_up
