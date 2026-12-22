// Compares ways to get the Docker image's text order: what a new connection costs with each, how many
// neighbouring strings of the corpus come the other way round, and a hash of the order.
// Usage: node candidates.mjs <server> <order recorded from the Docker image> <connections>
import { createHash } from 'node:crypto'
import { readFileSync } from 'node:fs'
import { connect, quote } from './postgres.mjs'

const [server, recorded, rounds] = process.argv.slice(2)
const docker = readFileSync(recorded, 'utf8').trim().split('\n').map(line => JSON.parse(line))
const icu = (locale, more = '') => `LOCALE_PROVIDER icu ICU_LOCALE '${locale}' ${more} LOCALE 'C'`
// The last field, when there is one, is written into the catalog over the language tag.
const candidates = [
  ['ICU und', icu('und')],
  ['ICU und-u-ka-shifted (now)', icu('und-u-ka-shifted')],
  ['ICU und-u-ka-shifted-kv-symbol', icu('und-u-ka-shifted-kv-symbol')],
  ['ICU @colAlternate=shifted, given to CREATE DATABASE', icu('@colAlternate=shifted')],
  ['ICU @colAlternate=shifted, in the catalog', icu('und'), '@colAlternate=shifted'],
  ['ICU @colAlternate=shifted;kv=symbol, in the catalog', icu('und'), '@colAlternate=shifted;kv=symbol'],
  ['ICU rules [alternate shifted]', icu('und', "ICU_RULES '[alternate shifted]'")],
  ['ICU rules [alternate shifted][maxVariable symbol]', icu('und', "ICU_RULES '[alternate shifted][maxVariable symbol]'")],
  ['builtin C.UTF-8', "LOCALE_PROVIDER builtin BUILTIN_LOCALE 'C.UTF-8' LOCALE 'C'"],
  ['builtin PG_UNICODE_FAST', "LOCALE_PROVIDER builtin BUILTIN_LOCALE 'PG_UNICODE_FAST' LOCALE 'C'"],
  ['libc en_US.UTF-8', "LOCALE_PROVIDER libc LOCALE 'en_US.UTF-8'"],
]
const admin = await connect(server)
const databases = []
for (const [name, options, catalog] of candidates) {
  const database = `candidate${databases.length}`
  try {
    await admin.query(`CREATE DATABASE ${database} TEMPLATE template0 ENCODING 'UTF8' ${options}`)
    if (catalog) await admin.query(`UPDATE pg_database SET datlocale = '${catalog}' WHERE datname = '${database}'`)
    databases.push({ name, database, times: [] })
  } catch (error) {
    console.log(`${name}: ${error.message}`)
  }
}
for (let round = 0; round < Number(rounds); round++) {
  for (const { database, times } of databases) {
    const client = await connect(server, database)
    times.push(client.ms)
    await client.end()
  }
}
const kinds = [...new Set(docker.map(([kind]) => kind))].sort()
const reversed = (order, kind) => {
  const strings = docker.filter(([k]) => !kind || k === kind)
  const place = new Map(order.map((line, i) => [docker[line][1], i]))
  return strings.slice(1).filter(([, s], i) => place.get(strings[i][1]) > place.get(s)).length
}
const middle = list => list.sort((a, b) => a - b)[list.length >> 1].toFixed(2)
console.log('| text order | datlocale | median connection, ms | pairs reversed | order | river | upper(ß) |\n| --- | --- | --- | --- | --- | --- | --- |')
const byKind = {}
for (const { name, database, times } of databases) {
  const client = await connect(server, database)
  await client.query('CREATE TABLE corpus (line int, s text)')
  await client.query(`INSERT INTO corpus SELECT n - 1, s FROM json_array_elements_text(${quote(JSON.stringify(docker.map(([, s]) => s)))}) WITH ORDINALITY AS t(s, n)`)
  const [[lines]] = await client.query('SELECT json_agg(line ORDER BY s) FROM corpus')
  const [[locale]] = await client.query('SELECT coalesce(datlocale, datcollate) || coalesce($$ $$ || daticurules, $$$$) FROM pg_database WHERE datname = current_database()')
  const [[queue, kind, upper]] = await client.query("SELECT 'queue2' < 'queue_aaa', 'job2' < 'job_aaa', upper('ß')")
  const order = JSON.parse(lines)
  const hash = createHash('sha256').update(order.map(line => docker[line][1]).join('\n')).digest('hex').slice(0, 12)
  byKind[name] = kinds.map(k => reversed(order, k))
  console.log(`| ${name} | ${locale} | ${middle(times)} | ${reversed(order)} | ${hash} | ${queue === 't' && kind === 't' ? 'passes' : 'fails'} | ${upper} |`)
  if (client.notices.length) console.log(`  notices: ${client.notices.join('; ')}`)
  await client.end()
}
console.log(`\n| kind | pairs | ${Object.keys(byKind).join(' | ')} |\n| --- ${'| --- '.repeat(1 + databases.length)}|`)
kinds.forEach((k, i) => console.log(`| ${k.replaceAll('|', '\\|')} | ${docker.filter(([x]) => x === k).length - 1} | ${Object.values(byKind).map(v => v[i]).join(' | ')} |`))
await admin.end()
