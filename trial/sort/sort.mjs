// Sorts the corpus in the Postgres at the given address and writes the order as JSON lines of
// [kind, string]. Prints the versions behind the order and a hash of it.
// Usage: node sort.mjs <address> <corpus> <output> [collation]
import { createHash } from 'node:crypto'
import { readFileSync, writeFileSync } from 'node:fs'
import { createRequire } from 'node:module'

const pg = createRequire(process.env.PG_FROM ?? import.meta.url)('pg')
const [address, corpus, output, collation] = process.argv.slice(2)
const lines = readFileSync(corpus, 'utf8').trim().split('\n')
const client = new pg.Client(address)
await client.connect()
const one = async (query) => Object.values((await client.query(query)).rows[0] ?? { none: 'none' })[0]
await client.query('CREATE TEMP TABLE corpus (line int, s text)')
await client.query('INSERT INTO corpus SELECT * FROM unnest($1::int[], $2::text[])', [lines.map((_, i) => i), lines.map(l => JSON.parse(l)[1])])
const { rows } = await client.query(`SELECT line FROM corpus ORDER BY s ${collation ? `COLLATE "${collation}"` : ''}`)
const order = rows.map(row => lines[row.line]).join('\n') + '\n'
writeFileSync(output, order)
console.log(JSON.stringify({
  strings: rows.length,
  hash: createHash('sha256').update(order).digest('hex').slice(0, 16),
  collation: collation ?? 'default',
  postgres: await one('SHOW server_version'),
  provider: await one('SELECT datlocprovider::text || \' \' || coalesce(datlocale, datcollate) FROM pg_database WHERE datname = current_database()'),
  databaseCollationVersion: await one('SELECT datcollversion FROM pg_database WHERE datname = current_database()'),
  icu: await one('SELECT icu_unicode_version()').catch(error => error.message),
  undXIcu: await one("SELECT collversion FROM pg_collation WHERE collname = 'und-x-icu'"),
}))
await client.end()
