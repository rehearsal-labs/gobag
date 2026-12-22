// Turns the JSON report of minio-js's functional tests into result lines. After a failed step the
// remaining steps of the same group do not run and count as skipped.
import { appendFileSync, readFileSync } from 'node:fs'
const { OUT, SIDE } = process.env
const report = JSON.parse(readFileSync(process.argv[2], 'utf8'))
const line = result => t => `minio-js ${SIDE} ${result} ${Math.round((t.duration ?? 0) / 1000)} ${t.fullTitle.replace(/[0-9a-f]{8}-[0-9a-f-]{27}/g, 'X').replace(/\s+/g, ' ')}\n`
appendFileSync(`${OUT}/stand-ins.txt`, [...report.passes.map(line('passed')), ...report.failures.map(line('failed')), ...report.pending.map(line('skipped'))].join(''))
appendFileSync(`${OUT}/minio-js-${SIDE}-errors.txt`, report.failures.map(t => `${t.fullTitle.replace(/\s+/g, ' ')}\t${String(t.err.message).replace(/\s+/g, ' ').slice(0, 300)}\n`).join(''))
