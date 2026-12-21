'use strict'

// Turns each build/<platform> folder into an npm package, packs it and the gobag package into
// dist/, and checks what every archive holds.
const assert = require('node:assert/strict')
const { execFileSync } = require('node:child_process')
const fs = require('node:fs')
const { join, relative } = require('node:path')

const root = join(__dirname, '..')
const { version, repository, license, optionalDependencies } = require('../package.json')
const targets = { 'darwin-arm64': ['darwin', 'arm64'], 'linux-arm64': ['linux', 'arm64'], 'linux-x64': ['linux', 'x64'] }
const host = process.platform + '-' + process.arch
const dist = join(root, 'dist')
const pack = folder => JSON.parse(execFileSync('npm', ['pack', '--json', '--offline', '--ignore-scripts',
  '--pack-destination', dist, folder], { encoding: 'utf8' }))[0]

assert.match(fs.readFileSync(join(root, 'main.go'), 'utf8'), new RegExp('const version = "' + version + '"'),
  'main.go and package.json give different versions.')
assert.deepEqual(Object.keys(optionalDependencies).sort(), Object.keys(targets).map(t => '@rehearsal-labs/gobag-' + t).sort())
assert(Object.values(optionalDependencies).every(v => v === version), 'Each platform package must have the same version.')
fs.rmSync(dist, { recursive: true, force: true })
fs.mkdirSync(dist)

for (const [target, [os, cpu]] of Object.entries(targets)) {
  const bundle = join(root, 'build', target)
  // Each machine builds only its own platform; CI brings the three bundles together.
  if (!fs.existsSync(join(bundle, 'gobag'))) {
    console.log('Skipped ' + target + ': scripts/bundle.sh has not built it on this machine.')
    continue
  }
  // npm leaves symbolic links and empty folders out of a package, so the bundle may hold neither.
  const files = []
  const walk = folder => {
    const entries = fs.readdirSync(folder, { withFileTypes: true })
    assert(entries.length > 0, 'Empty folder ' + folder)
    for (const entry of entries) {
      const path = join(folder, entry.name)
      assert(!entry.isSymbolicLink(), 'Symbolic link ' + path)
      if (entry.isDirectory()) walk(path)
      else files.push(relative(bundle, path))
    }
  }
  walk(bundle)
  for (const name of ['gobag', 'valkey-server', 'postgres/bin/postgres', 'postgres/bin/initdb']) {
    const bytes = fs.readFileSync(join(bundle, name))
    fs.accessSync(join(bundle, name), fs.constants.X_OK)
    assert.equal(bytes.readUInt32LE(0), os === 'darwin' ? 0xfeedfacf : 0x464c457f, name + ' is not a ' + os + ' binary')
    assert.equal(os === 'darwin' ? bytes.readUInt32LE(4) : bytes.readUInt16LE(18),
      os === 'darwin' ? 0x100000c : (cpu === 'arm64' ? 183 : 62), name + ' is not built for ' + cpu)
    if (name !== 'postgres/bin/postgres' && name !== 'postgres/bin/initdb') {
      assert(!bytes.includes('/Users/') && !bytes.includes('/home/'), 'Local path in ' + target + '/' + name)
    }
  }
  if (target === host) {
    assert.equal(execFileSync(join(bundle, 'gobag'), ['--version'], { encoding: 'utf8' }).trim(), 'gobag ' + version)
  }

  const staging = join(root, 'build', 'npm', target)
  fs.rmSync(staging, { recursive: true, force: true })
  fs.cpSync(bundle, staging, { recursive: true })
  fs.copyFileSync(join(root, 'LICENSE'), join(staging, 'LICENSE'))
  fs.writeFileSync(join(staging, 'README.md'), 'The ' + target + ' build of [Gobag](https://github.com/rehearsal-labs/gobag). ' +
    'Install `gobag`, which uses this package. The licences of the programs inside are in `licenses/`.\n')
  fs.writeFileSync(join(staging, 'package.json'), JSON.stringify({
    name: '@rehearsal-labs/gobag-' + target,
    version,
    description: 'The ' + target + ' build of Gobag',
    license,
    repository,
    os: [os],
    cpu: [cpu]
  }, null, 2) + '\n')
  const archive = pack(staging)
  assert.deepEqual(archive.files.map(file => file.path).sort(), [...files, 'LICENSE', 'README.md', 'package.json'].sort())
  for (const file of archive.files) {
    assert.equal(file.mode & 0o111, fs.statSync(join(staging, file.path)).mode & 0o111, 'Lost execute permission: ' + file.path)
  }
  console.log('Packed ' + archive.filename + ': ' + archive.files.length + ' files, ' +
    Math.round(archive.size / 1e5) / 10 + ' MB packed, ' + Math.round(archive.unpackedSize / 1e5) / 10 + ' MB unpacked')
}

const archive = pack(root)
assert.deepEqual(archive.files.map(file => file.path).sort(), ['LICENSE', 'README.md', 'npm/gobag.cjs', 'package.json', 'setup.md'])
console.log('Packed ' + archive.filename)
