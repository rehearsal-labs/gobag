#!/usr/bin/env python3
"""Judges an S3 server by the answers of AWS. README.md explains the levels, the evidence and the output."""

import argparse
import ast
import json
import os
import shutil
import subprocess
import sys
import time
import urllib.error
import urllib.request
from pathlib import Path

HERE = Path(__file__).resolve().parent
LEVELS = {
    'objects': 'Objects',
    'application': 'Application',
    'protection-step2': 'Protection, second step',
    'protection': 'Protection',
    'access': 'Access',
    'other': 'Other',
}
# "text": the status and the code of an error are AWS's, but its message or a detail is not. "exception": listed in
# exceptions.txt. Both are shown and are no failures.
FINE = 'passed', 'text', 'exception'
AWS = 'https://s3.us-east-1.amazonaws.com'
TARGETS = ['objects', 'application', 'protection-step2']
CEPH = 'https://github.com/ceph/s3-tests', '5b3987116eca0b4b8fa57d6b10f3db57bab196b6'
CEPH_TESTS = 's3tests/functional/test_s3.py', 's3tests/functional/test_headers.py'
LOCALSTACK = 'https://github.com/localstack/localstack', '8b9a79f05846835cf4dff63ab7eefdde9df83783'
LISTS = 'objects', 'application', 'protection', 'access'
RECORDS = ['localstack_snapshot.pytest.snapshot', 'judge_records']
LOCALSTACK_TESTS = [f'tests/aws/services/s3/test_s3{part}.py' for part in ('', '_api', '_cors', '_list_operations', '_preconditions')]
LOCALSTACK_FILES = [
    '/LICENSE.txt',
    '/tests/aws/services/s3/*.py',
    '/tests/aws/services/s3/*.snapshot.json',
    *(f'/localstack-core/localstack/{path}' for path in (
        'services/s3/headers.py', 'services/s3/utils.py', 'testing/pytest/marking.py',
        'testing/snapshots/transformer_utility.py', 'utils/strings.py', 'utils/sync.py',
    )),
]


def stop(message):
    print(f'The judge could not run: {message}', file=sys.stderr)
    sys.exit(2)


def run(*command, **options):
    return subprocess.run([str(part) for part in command], check=True, **options)


def rows(path):
    """The lines of a list file, split into their columns."""
    lines = (line for line in path.read_text().splitlines() if line and not line.startswith('#'))
    return [[column.strip() for column in line.split(' | ')] for line in lines]


def counted(level):
    if level == 'other':
        return []
    if level == 'protection-step2':
        return [row[0] for row in rows(HERE / 'levels/protection-step2.txt')]
    return [row[0] for row in rows(HERE / f'levels/{level}.txt') if len(row) == 1 or row[1] in ('as shipped', 'corrected')]


def fetch(folder, repository, files=None):
    """A clean checkout of one pinned commit. Only the first run needs the network."""
    url, commit = repository
    git = 'git', '-C', folder
    if not (folder / '.git').exists():
        run('git', 'init', '-q', folder)
        run(*git, 'remote', 'add', 'origin', url)
        if files:
            run(*git, 'sparse-checkout', 'set', '--no-cone', *files)
    if subprocess.run([*map(str, git), 'cat-file', '-e', f'{commit}^{{commit}}'], capture_output=True).returncode:
        run(*git, 'fetch', '-q', '--depth', '1', *(['--filter=blob:none'] if files else []), 'origin', commit)
    run(*git, 'checkout', '-q', '--force', '--detach', commit)
    run(*git, 'clean', '-fdxq')


def functions(suite):
    source = suite.read_text()
    return {node.name: ast.get_source_segment(source, node) for node in ast.parse(source).body if isinstance(node, ast.FunctionDef)}


def patch(folder, name, expected):
    """Applies a patch and checks that it changes the expected tests, and no others."""
    suite = folder / CEPH_TESTS[0]
    before = functions(suite)
    run('git', '-C', folder, 'apply', HERE / name)
    after = functions(suite)
    changed = {test for test in after if test.startswith('test_') and after[test] != before.get(test)}
    if changed != expected:
        stop(f'{name} and the lists differ on {sorted(changed ^ expected)}')


def exceptions(options):
    """The tests that Gobag's own rules decide, each with how it is judged and the reason."""
    return {row[0]: row[1:] for row in rows(HERE / 'exceptions.txt')} if options.rules == 'gobag' else {}


def python(work):
    """The Python of a virtual environment with the pinned requirements."""
    venv, wanted = work / 'venv', (HERE / 'requirements.txt').read_text()
    stamp = venv / 'requirements.txt'
    if not stamp.exists() or stamp.read_text() != wanted:
        run(sys.executable, '-m', 'venv', '--clear', venv)
        run(venv / 'bin/pip', '-q', '--disable-pip-version-check', 'install', '-r', HERE / 'requirements.txt')
        stamp.write_text(wanted)
    return venv / 'bin/python'


def run_tests(options, suite, plugins, folder, files, names, at_once):
    """Runs the named tests of one suite and returns the result of each."""
    work = options.work
    listed, written, log = work / 'tests.txt', work / 'results.json', work / f'{suite}.log'
    listed.write_text('\n'.join(names))
    written.unlink(missing_ok=True)
    environment = {
        **{name: os.environ[name] for name in ('PATH', 'HOME', 'TMPDIR', 'LANG') if name in os.environ},
        'PYTHONPATH': str(HERE / 'plugins'), 'PYTHONDONTWRITEBYTECODE': '1',
        'S3TEST_CONF': 's3tests.conf.SAMPLE', 'JUDGE_TESTS': str(listed), 'JUDGE_RESULTS': str(written),
        'JUDGE_RESPONSES': str(work / 'responses' / suite),
        # The AWS runtime makes the checksums that the records need, but it signs no lifetime of zero or less.
        'BOTO_DISABLE_CRT': str(suite == 'ceph'),
        **options.environment,
    }
    if options.save_responses:
        plugins = ['judge_recorder', *plugins]
    command = [
        python(work), '-m', 'pytest', *(f'-p{plugin}' for plugin in ('judge_results', *plugins, 'no:cacheprovider')),
        '--rootdir=.', '--noconftest', '-q', '--tb=short', '--timeout=120', '-W', 'ignore::pytest.PytestUnknownMarkWarning',
        *(['-n', at_once, '--maxschedchunk=1'] if at_once > 1 else []), *files,
    ]
    with log.open('a') as output:
        subprocess.run([str(part) for part in command], cwd=folder, env=environment, stdout=output, stderr=subprocess.STDOUT)
    if not written.exists():
        stop(f'pytest ended without results, see {log}')
    return json.loads(written.read_text())


def answers(endpoint):
    try:
        urllib.request.urlopen(endpoint, timeout=10)
    except urllib.error.HTTPError:
        return True
    except OSError:
        return False
    return True


def judge_ceph(options):
    folder = options.work / 's3-tests'
    fetch(folder, CEPH)
    patch(folder, 'corrections.patch', {row[0] for level in LISTS for row in rows(HERE / f'levels/{level}.txt') if row[1:2] == ['corrected']})
    if options.rules == 'gobag':
        patch(folder, 'exceptions.patch', {test for test, (how, _) in exceptions(options).items() if how.startswith('exceptions.patch')})
    names = list(dict.fromkeys(name for level in options.levels for name in counted(level)))
    # This test compares the whole list of buckets, so no other test may run beside it.
    alone = [name for name in names if name == 'test_list_buckets_paginated']
    results = {}
    for group, at_once in (alone, 1), ([name for name in names if name not in alone], options.at_once):
        if group:
            results |= run_tests(options, 'ceph', [*(['judge_aws'] if options.aws else []), 'judge_ceph'], folder, CEPH_TESTS, group, at_once)
    missing = {'outcome': 'missing', 'seconds': 0, 'reason': 'The suite has no such test'}
    return [{'suite': 'ceph', 'level': level, 'test': name, **results.get(name, missing)} for level in options.levels for name in counted(level)]


def judge_records(options):
    folder = options.work / 'localstack'
    fetch(folder, LOCALSTACK, LOCALSTACK_FILES)
    levels = {row[0]: row[1] for row in rows(HERE / 'records.txt') if row[1] in options.levels}
    if not levels:
        return []
    results = run_tests(options, 'records', RECORDS, folder, LOCALSTACK_TESTS, levels, options.at_once)
    ran = {name.split('[')[0] for name in results}
    results |= {name: {'outcome': 'missing', 'seconds': 0, 'reason': 'LocalStack has no such test'} for name in levels.keys() - ran}
    for name in exceptions(options).keys() & results.keys():
        if results[name]['outcome'] == 'failed':
            results[name]['outcome'] = 'exception'
    return [{'suite': 'records', 'level': levels[name.split('[')[0]], 'test': name, **result} for name, result in results.items()]


def report(options, results, seconds):
    """The table for people, as Markdown. It is also the job summary in GitHub Actions."""
    suites = {'ceph': 'ceph/s3-tests', 'records': 'Answers recorded from AWS'}
    lines = [f"| Level | {' | '.join(suites[suite] for suite in options.suites)} |", '|---' * (len(options.suites) + 1) + '|']
    groups = list(dict.fromkeys([LEVELS[level] for level in options.levels] + [LEVELS.get(result['level'], 'Other') for result in results]))
    for group in groups:
        cells = []
        for suite in options.suites:
            outcomes = [result['outcome'] for result in results if result['suite'] == suite and LEVELS.get(result['level'], 'Other') == group]
            text = f", {outcomes.count('text')} differ in error text" if 'text' in outcomes else ''
            text += f", {outcomes.count('exception')} by exception" if 'exception' in outcomes else ''
            cells.append(f"{outcomes.count('passed')} of {len(outcomes)}{text}" if outcomes else '')
        lines.append(f"| {group} | {' | '.join(cells)} |")
    lines.append(f'\n{seconds:.0f} seconds, rules: {options.rules}.')
    for group in groups:
        failed = [result for result in results if result['outcome'] not in FINE and LEVELS.get(result['level'], 'Other') == group]
        if failed:
            lines.append(f'\n{group}, not passed:\n')
            for result in failed:
                reason = result.get('reason', '').splitlines() or ['']
                lines.append(f"- `{result['test']}` ({suites[result['suite']]}, {result['outcome']}): {reason[0][:200]}")
    decided = [(result, reasons[result['test']]) for reasons in [exceptions(options)] for result in results if result['test'] in reasons]
    if decided:
        lines.append("\nDecided by Gobag's own rules and not by AWS's (exceptions.txt):\n")
        lines += [f"- `{result['test']}` ({result['outcome']}): {reason}" for result, (_, reason) in decided]
    return '\n'.join(lines) + '\n'


def compare(results, options):
    """Compares with a server whose departures from AWS are known, which is how the judge itself is tested."""
    failed = {result['test'] for result in results if result['outcome'] not in FINE}
    ran = {result['test'] for result in results}
    problems = []
    if options.known:
        known = {row[0] for row in rows(options.known)} & ran
        problems += [f'{name} failed and is not in {options.known.name}' for name in sorted(failed - known)]
        problems += [f'{name} passed, although {options.known.name} lists it' for name in sorted(known - failed)]
    if options.must_fail:
        problems += [f'{row[0]} should have failed: {row[1]}' for row in rows(options.must_fail) if row[0] not in failed]
    return problems


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    names = lambda text: [name.strip() for name in text.split(',') if name.strip()]
    parser.add_argument('--endpoint', help='address of the server, such as http://127.0.0.1:9000')
    parser.add_argument('--access-key', default=os.environ.get('JUDGE_ACCESS_KEY', 'gobag'))
    parser.add_argument('--secret-key', default=os.environ.get('JUDGE_SECRET_KEY', 'gobag'))
    parser.add_argument('--levels', type=names, default=['objects', 'application'], help=f"any of {', '.join(LEVELS)}")
    parser.add_argument('--required', type=names, help='levels that must pass in full. Default: those of --levels that have a target')
    parser.add_argument('--suites', type=names, default=['ceph', 'records'], help='ceph, records or both')
    parser.add_argument('--required-suites', type=names, default=['ceph'], help='suites that decide about the required levels')
    parser.add_argument('--rules', choices=['gobag', 'aws'], default='gobag', help='"aws" leaves out the exceptions in exceptions.txt')
    parser.add_argument('--known', type=Path, help='list of known failures: the run passes when exactly these fail')
    parser.add_argument('--must-fail', type=Path, help='list of tests that this server must fail')
    parser.add_argument('--save-responses', action='store_true', help='save every answer in WORK/responses, and ask questions.py')
    parser.add_argument('--aws', action='store_true', help='judge AWS itself, see README.md. Implies --rules aws and --save-responses')
    parser.add_argument('--at-once', type=int, default=4, help='tests at the same time')
    parser.add_argument('--work', type=Path, default=HERE.parents[2] / 'build/s3-judge', help='folder for the suites and the results')
    options = parser.parse_args()
    options.work = options.work.resolve()
    options.required = [level for level in options.levels if level in TARGETS] if options.required is None else options.required
    for level in options.levels + options.required:
        if level not in LEVELS:
            parser.error(f'unknown level {level}')
    if options.aws:
        options.endpoint, options.rules, options.save_responses = options.endpoint or AWS, 'aws', True
    if not options.endpoint:
        parser.error('--endpoint is missing')
    if not answers(options.endpoint):
        stop(f'nothing answers at {options.endpoint}')

    options.work.mkdir(parents=True, exist_ok=True)
    for log in options.work.glob('*.log'):
        log.unlink()
    shutil.rmtree(options.work / 'responses', ignore_errors=True)
    options.environment = {name: value for name, value in os.environ.items() if name.startswith('JUDGE_')}
    options.environment |= {
        'JUDGE_ENDPOINT': options.endpoint, 'JUDGE_ACCESS_KEY': options.access_key, 'JUDGE_SECRET_KEY': options.secret_key,
        # Nothing of the person's own AWS set-up may reach a test.
        'AWS_CONFIG_FILE': os.devnull, 'AWS_SHARED_CREDENTIALS_FILE': os.devnull, 'AWS_EC2_METADATA_DISABLED': 'true',
        'AWS_DEFAULT_REGION': 'us-east-1',
    }
    if options.aws and subprocess.run([python(options.work), HERE / 'plugins/judge_aws.py'], env=options.environment).returncode:
        stop('the accounts are not ready')
    started = time.monotonic()
    results = []
    if 'ceph' in options.suites:
        results += judge_ceph(options)
    if 'records' in options.suites:
        results += judge_records(options)
    if options.save_responses:
        run_tests(options, 'questions', RECORDS, HERE, ['questions.py'], functions(HERE / 'questions.py'), 1)
    (options.work / 'judge.json').write_text(json.dumps(results, indent=1))
    text = report(options, results, time.monotonic() - started)
    print(text)
    if 'GITHUB_STEP_SUMMARY' in os.environ:
        with open(os.environ['GITHUB_STEP_SUMMARY'], 'a') as summary:
            summary.write(text)

    if options.known or options.must_fail:
        problems = compare(results, options)
        print('\n'.join(problems) or 'The judge finds what is known of this server.')
        sys.exit(1 if problems else 0)
    failed = [result for result in results if result['outcome'] not in FINE and result['suite'] in options.required_suites and result['level'] in options.required]
    sys.exit(1 if failed else 0)


if __name__ == '__main__':
    main()
