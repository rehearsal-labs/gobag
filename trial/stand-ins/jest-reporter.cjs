// Records each kafkajs test as it finishes, so a run that is stopped keeps what it had.
const { appendFileSync } = require('node:fs')
const { OUT, SIDE } = process.env
const results = { passed: 'passed', failed: 'failed', pending: 'skipped', todo: 'skipped' }
module.exports = class {
  onTestResult(test, file) {
    const area = (test.path.match(/src\/([^/]+)/) || [])[1]
    if (file.testExecError) appendFileSync(`${OUT}/stand-ins.txt`, `kafkajs/${area} ${SIDE} failed 0 ${test.path.split('/src/')[1]}\n`)
    for (const t of file.testResults) {
      const name = t.fullName.replace(/\s+/g, ' ')
      appendFileSync(`${OUT}/stand-ins.txt`, `kafkajs/${area} ${SIDE} ${results[t.status]} ${Math.round((t.duration || 0) / 1000)} ${name}\n`)
      if (t.status === 'failed') appendFileSync(`${OUT}/kafkajs-${SIDE}-errors.txt`, `${name}\t${String(t.failureMessages[0]).replace(/\s+/g, ' ').slice(0, 400)}\n`)
    }
  }
}
