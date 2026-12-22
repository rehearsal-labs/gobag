// Turns the log of one of minio-go's functional tests into a result line: failed when any of its
// checks failed or it crashed. Usage: minio-go-results.mjs <log> <test> <exit code>
import { appendFileSync, readFileSync } from 'node:fs'
const { OUT, SIDE } = process.env
const [log, test, exitCode] = process.argv.slice(2)
const lines = readFileSync(log, 'utf8').split('\n')
const checks = lines.filter(line => line.startsWith('{')).map(line => JSON.parse(line))
const failures = checks.filter(check => check.status === 'FAIL').map(check => [check.function, check.message, JSON.stringify(check.error ?? '')])
if (exitCode !== '0') failures.push(['the test crashed', lines.find(line => line.startsWith('panic')) ?? `exit code ${exitCode}`, ''])
const result = failures.length ? 'failed' : checks.some(check => check.status === 'PASS') ? 'passed' : 'skipped'
appendFileSync(`${OUT}/stand-ins.txt`, `minio-go ${SIDE} ${result} 0 ${test}\n`)
appendFileSync(`${OUT}/minio-go-${SIDE}-errors.txt`, failures.map(failure => `${test}\t${failure.map(part => part.slice(0, 250)).join('\t')}\n`).join(''))
