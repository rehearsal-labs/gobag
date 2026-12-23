"""Replays the answers that LocalStack's S3 tests recorded from AWS against the server under judgement.

The tests import LocalStack, which is not installed. A few of its files are read from the checkout (REAL), the names the
tests use are defined below (NAMES), and every other name is an empty stand-in that no replayed test needs.
"""

import datetime
import functools
import importlib.abc
import importlib.util
import json
import os
import re
import socket
import sys
from importlib.machinery import ModuleSpec
from pathlib import Path
from types import SimpleNamespace
from urllib.parse import urlsplit

import boto3
import pytest
import requests
from botocore.auth import S3SigV4QueryAuth, SigV4QueryAuth
from botocore.awsrequest import AWSRequest
from botocore.config import Config
from botocore.credentials import Credentials
from botocore.exceptions import ClientError
from buckets import allow_customer_keys, empty, remove
from localstack_snapshot.snapshots import SnapshotSession
from localstack_snapshot.snapshots.transformer import RegexTransformer

endpoint = urlsplit(os.environ['JUDGE_ENDPOINT'])
port = endpoint.port or {'http': 80, 'https': 443}[endpoint.scheme]
address = f'{endpoint.scheme}://{endpoint.hostname}:{port}'
keys = os.environ['JUDGE_ACCESS_KEY'], os.environ['JUDGE_SECRET_KEY']
second_keys = os.environ.get('JUDGE_SECOND_ACCESS_KEY', keys[0]), os.environ.get('JUDGE_SECOND_SECRET_KEY', keys[1])
# The tests know the addresses of AWS themselves.
AWS = endpoint.hostname.endswith('.amazonaws.com')

CORE = Path('localstack-core').resolve()
REAL = {
    'localstack.services.s3.headers', 'localstack.services.s3.utils', 'localstack.testing.pytest.marking',
    'localstack.testing.snapshots.transformer_utility', 'localstack.utils.strings', 'localstack.utils.sync',
}


class HostAndPort(SimpleNamespace):
    def host_and_port(self):
        return f'{self.host}:{self.port}'


def service_url(host=None):
    return address


def client(service, region_name=None, config=None, aws_access_key_id=keys[0], aws_secret_access_key=keys[1], endpoint_url=None):
    return boto3.client(
        service, endpoint_url=endpoint_url or (None if AWS else address), region_name=region_name or 'us-east-1', config=config,
        aws_access_key_id=aws_access_key_id, aws_secret_access_key=aws_secret_access_key,
    )


NAMES = {
    'localstack.config': {
        'DEFAULT_ENCODING': 'utf-8',
        'S3_VIRTUAL_HOSTNAME': endpoint.hostname,
        'S3_SKIP_SIGNATURE_VALIDATION': False,
        'GATEWAY_LISTEN': [HostAndPort(host=endpoint.hostname, port=port)],
        'HostAndPort': HostAndPort,
        'internal_service_url': service_url,
        'external_service_url': service_url,
        'get_protocol': lambda: endpoint.scheme,
    },
    'localstack.constants': {'AWS_REGION_US_EAST_1': 'us-east-1', 'LOCALHOST_HOSTNAME': endpoint.hostname},
    'localstack.services.s3.constants': {'DEFAULT_PRE_SIGNED_ACCESS_KEY_ID': keys[0], 'DEFAULT_PRE_SIGNED_SECRET_ACCESS_KEY': keys[1]},
    'localstack.testing.aws.util': {'is_aws_cloud': lambda: AWS, 'in_default_partition': lambda: True},
    'localstack.testing.config': {
        'TEST_AWS_ACCESS_KEY_ID': keys[0], 'SECONDARY_TEST_AWS_ACCESS_KEY_ID': second_keys[0], 'SECONDARY_TEST_AWS_SECRET_ACCESS_KEY': second_keys[1],
    },
    'localstack.testing.pytest': {},
    'localstack.utils.aws.arns': {'get_partition': lambda region: 'aws'},
    'localstack.utils.net': {'IP_REGEX': r'^(\d{1,3}\.){3}\d{1,3}$'},
    'localstack.utils.urls': {'localstack_host': lambda custom_port=None: HostAndPort(host=endpoint.hostname, port=port)},
    'moto.wafv2.models': {'US_EAST_1_REGION': 'us-east-1'},
}


class StandIn(type):
    """An empty class whose attributes are their own names, as the members of LocalStack's string enums are."""

    def __getattr__(cls, name):
        if name.startswith('__'):
            raise AttributeError(name)
        return name


class StandIns(importlib.abc.MetaPathFinder, importlib.abc.Loader):
    def find_spec(self, name, path=None, target=None):
        if name in REAL:
            return importlib.util.spec_from_file_location(name, CORE / f"{name.replace('.', '/')}.py")
        if name.split('.')[0] in ('localstack', 'moto'):
            return ModuleSpec(name, self, is_package=True)

    def create_module(self, spec):
        return None

    def exec_module(self, module):
        def missing(name):
            whole = f'{module.__name__}.{name}'
            if name.startswith('__'):
                raise AttributeError(name)
            if whole in REAL | NAMES.keys():
                return importlib.import_module(whole)
            return StandIn(name, (), {'__init__': lambda self, *values, **options: None})

        module.__getattr__ = missing
        vars(module).update(NAMES.get(module.__name__, {}))
        if module.__name__ == 'localstack.testing.pytest':
            module.markers = importlib.import_module('localstack.testing.pytest.marking').Markers


sys.meta_path.insert(0, StandIns())

look_up = socket.getaddrinfo


def look_up_the_server_only(host, *rest, **options):
    name = host.decode() if isinstance(host, bytes) else host
    if name != endpoint.hostname and not (AWS and name.endswith('.amazonaws.com')):
        raise OSError(f'The judge only talks to {endpoint.hostname}, not to {name}')
    return look_up(host, *rest, **options)


socket.getaddrinfo = look_up_the_server_only


class Clients:
    """What LocalStack calls a client factory: Clients(region_name=...).s3 is a client, and an instance makes more of them."""

    def __init__(self, **options):
        self.options = options

    def __call__(self, **options):
        return Clients(**{**self.options, **options})

    def __getattr__(self, service):
        if service.startswith('__'):
            raise AttributeError(service)
        made = client(service, **self.options)
        setattr(self, service, made)
        return made

    def get_client(self, service_name, **options):
        return client(service_name, **options)


def signed(method, url, data=None, params=None, headers=None, signer=None):
    """Signs a request with a signer of botocore and sends it."""
    request = AWSRequest(method=method, url=address + url if url.startswith('/') else url, data=data, params=params, headers=headers)
    (signer or S3SigV4QueryAuth(Credentials(*keys), 's3', 'us-east-1')).add_auth(request)
    prepared = request.prepare()
    return requests.request(method, prepared.url, data=prepared.body, headers=dict(prepared.headers))


class SigningClient:
    def __init__(self, signer):
        self.signer = signer

    def __getattr__(self, method):
        return functools.partial(signed, method.upper(), signer=self.signer)


def pytest_collectstart(collector):
    """Fits a test file to a server with one address and without public buckets."""
    if AWS or not isinstance(collector, pytest.Module):
        return
    module = collector.obj
    module._bucket_url_vhost = lambda bucket_name, region='', localstack_host=None: f'{address}/{bucket_name}'
    if hasattr(module, 'allow_bucket_acl'):
        module.allow_bucket_acl = allow_bucket_acl
    if collector.path.name == 'test_s3_cors.py':
        # They read public objects without a signature to see the CORS headers. A signed request gets the same headers.
        module.requests = SimpleNamespace(
            Response=requests.Response, options=requests.options, get=functools.partial(signed, 'GET'), put=functools.partial(signed, 'PUT'),
        )


def pytest_collection_modifyitems(items):
    # Two kinds of variants say nothing about a server: those with an address for each bucket need a domain name, and
    # those with verify_signature=False test a setting of LocalStack.
    def judged(item):
        values = item.callspec.params if hasattr(item, 'callspec') else {}
        return (AWS or not values.get('use_virtual_address')) and values.get('verify_signature') is not False

    items[:] = [item for item in items if judged(item)]
    for item in items:
        # LocalStack skips the tests where it is known to differ from AWS. Another server may be better.
        for node in item.listchain():
            node.own_markers = [marker for marker in node.own_markers if marker.name != 'skip']


@pytest.fixture
def allow_bucket_acl(s3_bucket):
    s3 = client('s3')
    for step in s3.delete_bucket_ownership_controls, s3.delete_public_access_block:
        try:
            step(Bucket=s3_bucket)
        except ClientError as error:
            # A server without this setting accepts ACLs as it is.
            if error.response['Error']['Code'] != 'NotImplemented':
                raise


# A record has a name such as <version-id:2> in place of a value that is new in every run.
NAME = re.compile(r'<[\w-]+:\d+>')
# AWS returns this since April 2026, after the records were made.
NEWER = {'BlockedEncryptionTypes'}
# These belong to the connection and not to S3.
OF_THE_CONNECTION = {'connection', 'content-length', 'date', 'keep-alive', 'server', 'transfer-encoding'}


class Differences:
    """Compares two answers field by field."""

    def __init__(self):
        self.same_name = {}

    def between(self, aws, server, path):
        if isinstance(aws, dict) and isinstance(server, dict):
            if {'x-amz-id-2', 'x-amz-request-id'} & {name.lower() for name in aws}:
                aws, server = self.headers(aws, server)
            for name in sorted(aws.keys() | server.keys() - NEWER):
                yield from self.between(aws.get(name, 'nothing'), server.get(name, 'nothing'), f'{path}.{name}')
        elif isinstance(aws, list) and isinstance(server, list) and len(aws) == len(server):
            if path.endswith(('.Deleted', '.Errors', '.TagSet')):
                # AWS returns these in no particular order.
                aws, server = (sorted(rows, key=json.dumps) for rows in (aws, server))
            for place, pair in enumerate(zip(aws, server)):
                yield from self.between(*pair, f'{path}[{place}]')
        elif aws != server and not self.renamed(aws, server):
            yield f'{path}: AWS {json.dumps(aws)}, server {json.dumps(server)}'

    def headers(self, aws, server):
        """Headers have names in any case, and a server may send more of them than AWS as long as they are not S3's."""
        aws, server = ({name.lower(): value for name, value in headers.items()} for headers in (aws, server))
        for name in OF_THE_CONNECTION - (aws.keys() & server.keys()):
            aws.pop(name, None), server.pop(name, None)
        if 'vary' in aws and 'vary' in server:
            listed, sent = ({name.strip().lower() for name in headers['vary'].split(',')} for headers in (aws, server))
            if listed <= sent:
                server['vary'] = aws['vary']
        return aws, {name: value for name, value in server.items() if name in aws or name.startswith(('x-amz-', 'access-control-'))}

    def renamed(self, aws, server):
        """The numbers in the names count from the first answer, so they shift when a field is missing. What matters is
        that the same value has the same name everywhere."""
        if not (isinstance(aws, str) and isinstance(server, str)) or NAME.sub('', aws) != NAME.sub('', server):
            return False
        pairs = list(zip(NAME.findall(aws), NAME.findall(server), strict=True))
        return bool(pairs) and all(self.same_name.setdefault(('aws', a), b) == b and self.same_name.setdefault(('server', b), a) == a for a, b in pairs)


class ErrorTextDiffers(AssertionError):
    """The status and the code of every error are right, but not its message or the details beside it."""


ERROR_TEXT = re.compile(r'\.Error\.(?!Code:)|\.Errors\[\d+\]\.Message:')


def internal_error(answer):
    return isinstance(answer, dict) and answer.get('ResponseMetadata', {}).get('HTTPStatusCode') == 500


def compare(session, verify=True, skipped=None):
    """Compares whole answers. LocalStack skips the fields where it differs from AWS itself; here they count.

    An internal error of AWS is no example to follow, so there any error will do."""
    session.skip_verification_paths = []
    server = session._transform(session.observed_state)
    differences = Differences()
    recorded = {name: session.recorded_state[name] for name in session.called_keys}
    found = [line for name, aws in recorded.items() if not internal_error(aws) for line in differences.between(aws, server[name], name)]
    # What a program acts on comes first.
    found.sort(key=lambda line: bool(ERROR_TEXT.search(line)))
    if found:
        raise (ErrorTextDiffers if ERROR_TEXT.search(found[0]) else AssertionError)('\n'.join(found))


SnapshotSession._assert_all = compare


@pytest.fixture
def aws_client():
    return Clients()


@pytest.fixture
def aws_client_factory():
    return Clients()


@pytest.fixture
def aws_session():
    return boto3.Session(*keys, region_name='us-east-1')


@pytest.fixture
def aws_http_client_factory():
    def make(service, region=None, signer_factory=SigV4QueryAuth, aws_access_key_id=None, aws_secret_access_key=None, **ignored):
        return SigningClient(signer_factory(Credentials(aws_access_key_id or keys[0], aws_secret_access_key or keys[1]), service, region or 'us-east-1'))

    return make


@pytest.fixture
def region_name():
    return 'us-east-1'


@pytest.fixture
def secondary_region_name():
    return 'us-west-2'


@pytest.fixture
def account_id():
    return os.environ.get('JUDGE_ACCOUNT_ID', '123456789012')


@pytest.fixture
def secondary_account_id():
    return os.environ.get('JUDGE_SECOND_ACCOUNT_ID', '210987654321')


@pytest.fixture
def snapshot(_snapshot_session, account_id, region_name):
    # The same replacements as LocalStack makes in its records.
    from localstack.testing.snapshots.transformer_utility import SNAPSHOT_BASIC_TRANSFORMER, TransformerUtility

    _snapshot_session.transform = TransformerUtility
    for found, written in (account_id, '1' * 12), (region_name, '<region>'), ('arn:aws:', 'arn:<partition>:'):
        _snapshot_session.add_transformer(RegexTransformer(found, written), priority=2)
    _snapshot_session.add_transformer(SNAPSHOT_BASIC_TRANSFORMER, priority=2)
    return _snapshot_session


@pytest.fixture
def s3_empty_bucket():
    return functools.partial(empty, client('s3'))


@pytest.fixture
def s3_create_bucket_with_client():
    made = []

    def create(s3_client, **options):
        options.setdefault('Bucket', f'test-bucket-{os.urandom(6).hex()}')
        answer = s3_client.create_bucket(**options)
        made.append(options['Bucket'])
        if AWS and 'SSEC' in os.environ['PYTEST_CURRENT_TEST']:
            allow_customer_keys(s3_client, options['Bucket'])
        return answer

    yield create
    for bucket in made:
        try:
            remove(client('s3'), bucket)
        except Exception as error:
            print('Left behind:', bucket, error)


@pytest.fixture
def s3_create_bucket(s3_create_bucket_with_client):
    def create(**options):
        options.setdefault('Bucket', f'test-bucket-{os.urandom(6).hex()}')
        s3_create_bucket_with_client(client('s3'), **options)
        return options['Bucket']

    return create


@pytest.fixture
def s3_bucket(s3_create_bucket):
    return s3_create_bucket()


@pytest.fixture
def cleanups():
    steps = []
    yield steps
    for step in reversed(steps):
        try:
            step()
        except Exception as error:
            print('Not cleaned up:', error)
