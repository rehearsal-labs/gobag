'use strict'

// Publish only archives verified by CI. A retry must never silently accept
// a version published from different bytes, even if the version matches.
const assert = require('node:assert/strict')
const { execFileSync } = require('node:child_process')
const { createHash } = require('node:crypto')
const { readFileSync } = require('node:fs')
const { name, version, optionalDependencies } = require('../package.json')

async function release() {
  const mode = process.argv[2]
  assert(['dry-run', 'publish'].includes(mode))
  const publish = mode === 'publish'
  if (publish) {
    assert.equal(process.env.GITHUB_REPOSITORY, 'rehearsal-labs/gobag')
    assert.equal(process.env.GITHUB_REF, 'refs/heads/main')
    assert.equal(process.env.GITHUB_EVENT_NAME, 'workflow_dispatch')
  }
  const packages = [...Object.keys(optionalDependencies), name]
  for (const id of packages) {
    const archive = './dist/' + id.replace(/^@/, '').replace('/', '-') + '-' + version + '.tgz'
    const pkg = JSON.parse(execFileSync('tar', ['-xzOf', archive, 'package/package.json']))
    assert.equal(pkg.name, id)
    assert.equal(pkg.version, version)
    const args = ['publish', '--access', 'public', '--ignore-scripts', archive]
    if (!publish) {
      // A clean offline cache also works when this version is already on npm.
      execFileSync('npm', [...args, '--dry-run', '--offline'], { stdio: 'inherit' })
      continue
    }
    const response = await fetch('https://registry.npmjs.org/' + id.replace('/', '%2f') + '/' + version,
      { signal: AbortSignal.timeout(15000) })
    if (response.status === 404) {
      execFileSync('npm', [...args, '--provenance'], { stdio: 'inherit' })
      continue
    }
    assert(response.ok, 'npm lookup failed for ' + id + ' (' + response.status + ')')
    const integrity = 'sha512-' + createHash('sha512').update(readFileSync(archive)).digest('base64')
    assert.equal((await response.json()).dist.integrity, integrity, id + ' has a different archive on npm')
    console.log(id + '@' + version + ' is already published with the same integrity.')
  }
}

release().catch(error => { console.error(error.message); process.exitCode = 1 })
