// Makes a Postgres data folder the way Gobag does, writes ICU's keyword spelling of the order into
// the catalog in single-user mode, and checks what a server started from it does.
// Usage: node template.mjs <folder of a Postgres build> <new folder> <order recorded from Docker>
import { execFileSync, spawn } from 'node:child_process'
import { readFileSync } from 'node:fs'
import { createServer } from 'node:net'
import { connect, quote } from './postgres.mjs'

const [build, data, recorded] = process.argv.slice(2)
const wanted = '@colAlternate=shifted;kv=symbol'
const took = (what, run) => { const start = performance.now(); run(); console.log(`${what}: ${(performance.now() - start).toFixed(0)} ms`) }
took(`initdb --icu-locale='${wanted}'`, () => execFileSync(`${build}/bin/initdb`, ['-D', data, '-U', 'postgres', '-A', 'trust', '-E', 'UTF8', '--locale=C', '--locale-provider=icu', `--icu-locale=${wanted}`, '--no-sync', '--no-instructions']))
const single = sql => execFileSync(`${build}/bin/postgres`, ['--single', '-D', data, '-c', 'fsync=off', 'template1'], { input: `${sql}\n`, stdio: ['pipe', 'pipe', 'pipe'] }).toString()
console.log('initdb stored', [...new Set(single('SELECT datlocale FROM pg_database').match(/datlocale = "[^"]*"/g))].join(', '))
took('the update in single-user mode', () => single(`UPDATE pg_database SET datlocale = '${wanted}'`))

const port = await new Promise(resolve => { const s = createServer().listen(0, '127.0.0.1', () => { const { port } = s.address(); s.close(() => resolve(port)) }) })
const server = spawn(`${build}/bin/postgres`, ['-D', data, '-p', port, '-c', 'listen_addresses=127.0.0.1', '-c', 'unix_socket_directories=', '-c', 'fsync=off'], { stdio: ['ignore', 'ignore', 'pipe'] })
let log = ''
server.stderr.on('data', d => { log += d })
while (!log.includes('ready to accept connections')) await new Promise(resolve => setTimeout(resolve, 20))
const url = `postgres://postgres@127.0.0.1:${port}/postgres`
const admin = await connect(url)
const attempts = {
  plain: '', 'from template0': 'TEMPLATE template0', 'with encoding': "ENCODING 'UTF8'",
  'as pg_dump --create writes it': `TEMPLATE template0 ENCODING 'UTF8' LOCALE_PROVIDER icu LOCALE 'C' ICU_LOCALE '${wanted}'`,
  'the tag, from template1': "LOCALE_PROVIDER icu ICU_LOCALE 'und-u-ka-shifted-kv-symbol'",
}
for (const [i, [name, options]] of Object.entries(attempts).entries()) {
  try {
    await admin.query(`CREATE DATABASE made${i} ${options}`)
    const times = []
    let client
    for (let round = 0; round < 60; round++) { client = await connect(url, `made${i}`); times.push(client.ms); if (round < 59) await client.end() }
    const [[locale, version]] = await client.query('SELECT datlocale, datcollversion FROM pg_database WHERE datname = current_database()')
    console.log(`CREATE DATABASE ${name}: ${locale}, version ${version}, connection ${times.sort((a, b) => a - b)[30].toFixed(2)} ms, notices ${client.notices.length}`)
    await client.end()
  } catch (error) { console.log(`CREATE DATABASE ${name}: ${error.message}`) }
}
const client = await connect(url, 'made0')
await client.query('CREATE TABLE corpus (s text)')
await client.query(`INSERT INTO corpus SELECT * FROM json_array_elements_text(${quote(JSON.stringify(readFileSync(recorded, 'utf8').trim().split('\n').map(line => JSON.parse(line)[1])))})`)
await client.query('CREATE INDEX ON corpus (s); ANALYZE corpus')
const [[sorted]] = await client.query('SELECT md5(string_agg(s, $$|$$ ORDER BY s)) FROM corpus')
await client.query('SET enable_sort = off; SET enable_seqscan = off')
const [[indexed]] = await client.query('SELECT md5(string_agg(s, $$|$$)) FROM (SELECT s FROM corpus ORDER BY s) AS t')
await client.query('SET enable_hashjoin = off; SET enable_mergejoin = off')
const [[found]] = await client.query('SELECT count(*) FROM (SELECT DISTINCT s FROM corpus) a JOIN (SELECT DISTINCT s FROM corpus) b USING (s)')
const [[distinct]] = await client.query('SELECT count(DISTINCT s) FROM corpus')
console.log(`index order equals sorted order: ${sorted === indexed}; ${found} of ${distinct} strings found by index lookup`)
await client.query("CREATE COLLATION made (provider = icu, locale = 'und-u-ka-shifted-kv-symbol')")
const [[same]] = await client.query('SELECT array_agg(s ORDER BY s) = array_agg(s ORDER BY s COLLATE made) FROM corpus')
console.log(`same order as the language tag: ${same}`)
await client.end(); await admin.end()
server.kill('SIGINT')
await new Promise(resolve => server.on('exit', resolve))
const odd = log.split('\n').filter(line => /WARNING|ERROR|FATAL|collation/.test(line))
console.log(`warnings and errors in the server's log: ${odd.length ? `\n  ${odd.join('\n  ')}` : 'none'}`)
