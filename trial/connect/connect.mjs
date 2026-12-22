// Times new connections to one Postgres server, one at a time, with databases that differ only in
// where their text order comes from. Usage: node connect.mjs <label> <address of a database>
import { createRequire } from 'node:module'

const pg = createRequire(process.env.PG_FROM ?? import.meta.url)('pg')
const [label, address] = process.argv.slice(2)
const kinds = {
  default: '',
  'ICU, shifted': "TEMPLATE template0 LOCALE_PROVIDER icu ICU_LOCALE 'und-u-ka-shifted' LOCALE 'C'",
  'ICU, shifted, symbols too': "TEMPLATE template0 LOCALE_PROVIDER icu ICU_LOCALE 'und-u-ka-shifted-kv-symbol' LOCALE 'C'",
  'ICU, plain': "TEMPLATE template0 LOCALE_PROVIDER icu ICU_LOCALE 'und' LOCALE 'C'",
  'no ICU': "TEMPLATE template0 LOCALE_PROVIDER builtin BUILTIN_LOCALE 'C.UTF-8' LOCALE 'C'",
}
const names = Object.keys(kinds)
const admin = new pg.Client(address)
await admin.connect()
for (const [i, name] of names.entries()) await admin.query(`CREATE DATABASE connect${i} ${kinds[name]}`)
const times = names.map(() => ({ connect: [], first: [], second: [] }))
for (let round = 0; round < 150; round++) {
  for (const i of names.keys()) {
    const url = new URL(address)
    url.pathname = `/connect${i}`
    const client = new pg.Client(url.href)
    const marks = [performance.now()]
    await client.connect()
    marks.push(performance.now())
    await client.query("SELECT 'ab' < 'a c'")
    marks.push(performance.now())
    await client.query("SELECT 'ab' < 'a d'")
    marks.push(performance.now())
    await client.end()
    Object.values(times[i]).forEach((list, step) => list.push(marks[step + 1] - marks[step]))
  }
}
const middle = list => list.sort((a, b) => a - b)[list.length >> 1].toFixed(2)
for (const [i, name] of names.entries()) console.log(`| ${label} | ${name} | ${Object.values(times[i]).map(middle).join(' | ')} |`)
await admin.end()
