#!/usr/bin/env node
'use strict'

const { spawn } = require('node:child_process')
const { constants } = require('node:os')
const { dirname, join } = require('node:path')

const platform = process.platform + '-' + process.arch
if (!['darwin-arm64', 'linux-x64', 'linux-arm64'].includes(platform)) {
  console.error('Gobag has no package for ' + platform + '. It runs on macOS on Apple Silicon and on Linux on x64 and ARM64.')
  process.exit(1)
}
let binary
try {
  binary = join(dirname(require.resolve('@rehearsal-labs/gobag-' + platform + '/package.json')), 'gobag')
} catch {
  // npm leaves the platform package out when optional dependencies are turned off.
  console.error('Gobag could not find its package for ' + platform + '. Install gobag again with optional dependencies.')
  process.exit(1)
}

const child = spawn(binary, process.argv.slice(2), { stdio: 'inherit' })
// Gobag stops its services before it exits, so this process waits for it and passes signals on.
for (const signal of ['SIGINT', 'SIGTERM', 'SIGHUP']) {
  process.on(signal, () => child.kill(signal))
}
child.on('error', error => {
  console.error('Gobag could not start the binary for ' + platform + ': ' + error.message + '. Install gobag again.')
  process.exitCode = 1
})
child.on('exit', (code, signal) => {
  process.exitCode = signal ? 128 + constants.signals[signal] : code
})
