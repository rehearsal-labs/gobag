"""Opens every new bucket as the ceph suite expects it. Only for the run against AWS (judge.py --aws).

The suite was written before AWS closed new buckets by default: ACLs refused, public access blocked and the customer's
encryption keys switched off. LocalStack's tests open their buckets themselves. Run as a program, this file checks the
two accounts before the first test.
"""

import os
import sys

import boto3
from buckets import allow_customer_keys

make_client = boto3.client


def client(service_name, **options):
    made = make_client(service_name, **options)
    if service_name != 's3':
        return made
    create = made.create_bucket

    def create_bucket(**options):
        # AWS refuses a public ACL while the new bucket blocks public access, so the ACL follows afterwards.
        acl = options.pop('ACL', None)
        answer = create(**{'ObjectOwnership': 'ObjectWriter', **options})
        made.delete_public_access_block(Bucket=options['Bucket'])
        if 'bucket_encryption' not in os.environ.get('PYTEST_CURRENT_TEST', ''):
            allow_customer_keys(made, options['Bucket'])
        if acl:
            made.put_bucket_acl(Bucket=options['Bucket'], ACL=acl)
        return answer

    made.create_bucket = create_bucket
    return made


def check():
    """The clean-up deletes every bucket that a test made, so nothing else may live in the two accounts."""
    # A server on this machine stands in for AWS when this mode is tried out.
    address = {} if os.environ['JUDGE_ENDPOINT'].endswith('.amazonaws.com') else {'endpoint_url': os.environ['JUDGE_ENDPOINT']}
    accounts = []
    for number in '', 'SECOND_':
        keys = [os.environ.get(f'JUDGE_{number}{name}_KEY') for name in ('ACCESS', 'SECRET')]
        if not all(keys):
            print(f'JUDGE_{number}ACCESS_KEY is not set, so the tests with two accounts say nothing.')
            continue
        options = {'aws_access_key_id': keys[0], 'aws_secret_access_key': keys[1], 'region_name': 'us-east-1', **address}
        accounts.append(make_client('sts', **options).get_caller_identity()['Account'])
        if make_client('s3', **options).list_buckets()['Buckets']:
            sys.exit(f'The account of JUDGE_{number}ACCESS_KEY has buckets. The judge needs an account with nothing else in it.')
    if accounts[:1] != [os.environ.get('JUDGE_ACCOUNT_ID')]:
        sys.exit('JUDGE_ACCOUNT_ID is not the account of JUDGE_ACCESS_KEY.')
    if len(set(accounts)) != len(accounts):
        sys.exit('Both key pairs belong to the same account.')


if __name__ == '__main__':
    check()
else:
    boto3.client = client
