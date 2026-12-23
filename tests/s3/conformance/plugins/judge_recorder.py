"""Saves every request and the whole answer to it in $JUDGE_RESPONSES, one JSON object per line. Used with --save-responses.

What identifies an account is replaced: keys, signatures, account numbers and the ids of owners.
"""

import hashlib
import io
import json
import os
import re
from pathlib import Path

from urllib3 import HTTPResponse
from urllib3.connectionpool import HTTPConnectionPool

LARGEST = 64 * 1024
folder = Path(os.environ['JUDGE_RESPONSES'])
folder.mkdir(parents=True, exist_ok=True)
saved = (folder / f"{os.environ.get('PYTEST_XDIST_WORKER', 'main')}.jsonl").open('a')
NAMES = 'ACCESS_KEY', 'SECRET_KEY', 'ACCOUNT_ID', 'SECOND_ACCESS_KEY', 'SECOND_SECRET_KEY', 'SECOND_ACCOUNT_ID', 'KMS_KEY', 'SECOND_KMS_KEY'
private = {os.environ[f'JUDGE_{name}']: f"<{name.lower().replace('_', '-')}>" for name in NAMES if os.environ.get(f'JUDGE_{name}')}
IDENTIFYING = [
    (re.compile(r'(Signature=)[^&\s"]+'), r'\1<signature>'),
    # An owner has an id of 64 characters. A SHA-256 has the same form and is lost with it.
    (re.compile(r'\b[0-9a-f]{64}\b'), '<64-characters>'),
    (re.compile(r'(<DisplayName>)[^<]+'), r'\1<display-name>'),
    (re.compile(r'(arn:aws:\w+:[\w-]*:)\d{12}'), r'\1<account>'),
]


def clean(text):
    for value, name in private.items():
        text = text.replace(value, name)
    for pattern, replacement in IDENTIFYING:
        text = pattern.sub(replacement, text)
    return text


def body(data):
    if isinstance(data, str):
        data = data.encode()
    if not data:
        return ''
    if not isinstance(data, (bytes, bytearray)):
        return f'<{type(data).__name__}>'
    if b'form-data; name=' in data[:LARGEST]:
        return '<form>'
    if len(data) > LARGEST:
        return f'<{len(data)} bytes, md5 {hashlib.md5(data).hexdigest()}>'
    return clean(data.decode('utf-8', 'backslashreplace'))


def headers(items):
    return {str(name): clean(value.decode('latin-1') if isinstance(value, bytes) else str(value)) for name, value in items if name.lower() != 'authorization'}


send = HTTPConnectionPool.urlopen


def urlopen(self, method, url, **options):
    """botocore and requests both come through here, and both read the answer from the stream afterwards."""
    answer = send(self, method, url, **options)
    content = answer.read(decode_content=False)
    saved.write(json.dumps({
        'test': os.environ.get('PYTEST_CURRENT_TEST', '').split(' ')[0].split('::', 1)[-1],
        'request': {'method': method, 'host': self.host, 'url': clean(url), 'headers': headers(options['headers'].items()), 'body': body(options.get('body'))},
        'answer': {'status': answer.status, 'reason': answer.reason, 'headers': headers(answer.headers.items()), 'body': body(content)},
    }) + '\n')
    saved.flush()
    return HTTPResponse(
        body=io.BytesIO(content), headers=answer.headers, status=answer.status, version=answer.version, reason=answer.reason,
        preload_content=False, decode_content=False, request_method=method,
    )


HTTPConnectionPool.urlopen = urlopen
