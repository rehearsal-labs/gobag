"""Runs only the tests named in $JUDGE_TESTS and writes the result of each one to $JUDGE_RESULTS."""

import json
import os
from pathlib import Path

WANTED = set(Path(os.environ['JUDGE_TESTS']).read_text().splitlines())
# These write thousands of objects one after the other.
SLOW = (
    'test_bucket_list_delimiter_not_skip_special', 'test_multi_object_delete_key_limit', 'test_multi_objectv2_delete_key_limit',
    'test_s3_put_more_than_1000_items',
)
results = {}


def test_name(nodeid):
    return nodeid.split('::', 1)[-1]


def pytest_collection_modifyitems(items):
    # The records are listed by function, without the parameters in brackets.
    items[:] = [item for item in items if {test_name(item.nodeid), test_name(item.nodeid).split('[')[0]} & WANTED]
    # With --maxschedchunk=1 every worker begins with two tests, so each slow one gets a worker of its own.
    slow = [item for item in items if item.name in SLOW]
    items[:] = [item for item in items if item not in slow]
    for place, item in enumerate(slow):
        items.insert(place * 2, item)


def pytest_runtest_logreport(report):
    result = results.setdefault(test_name(report.nodeid), {'outcome': 'passed', 'seconds': 0})
    result['seconds'] = round(result['seconds'] + report.duration, 2)
    if report.outcome == 'passed' or result['outcome'] != 'passed' or report.when == 'teardown':
        return
    result['outcome'] = report.outcome
    if report.skipped:
        result['reason'] = str(report.longrepr[-1])
        return
    crash = getattr(report.longrepr, 'reprcrash', None)
    result['reason'] = (crash.message if crash else report.longreprtext).strip()[:600]
    result['details'] = report.longreprtext[-4000:]
    if 'ErrorTextDiffers' in result['reason']:
        result['outcome'] = 'text'


def pytest_sessionfinish(session):
    if not hasattr(session.config, 'workerinput'):
        Path(os.environ['JUDGE_RESULTS']).write_text(json.dumps(results))
