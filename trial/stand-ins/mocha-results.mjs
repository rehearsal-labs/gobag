// Turns the JSON lines of minio-js's functional tests into result lines. After a failed step the
// remaining steps of the same group do not run and are not reported.
import { appendFileSync, readdirSync, readFileSync } from 'node:fs'
const { OUT, SIDE } = process.env
const folder = process.argv[2]
const results = new Map() // by name, since one group's name can begin with another's
for (const file of readdirSync(folder)) {
  for (const line of readFileSync(`${folder}/${file}`, 'utf8').split('\n')) {
    if (!/^\["(pass|fail|hung)"/.test(line)) continue
    const [result, test] = JSON.parse(line)
    const name = test.fullTitle.replace(/[0-9a-f]{8}-[0-9a-f-]{27}/g, 'X').replace(/\s+/g, ' ')
    results.set(name, { result: { pass: 'passed', fail: 'failed', hung: 'hung' }[result], ...test })
  }
}
for (const [name, { result, duration, err }] of results) {
  appendFileSync(`${OUT}/stand-ins.txt`, `minio-js ${SIDE} ${result} ${Math.round((duration ?? 0) / 1000)} ${name}\n`)
  if (err) appendFileSync(`${OUT}/minio-js-${SIDE}-errors.txt`, `${name}\t${String(err).replace(/\s+/g, ' ').slice(0, 300)}\n`)
}
