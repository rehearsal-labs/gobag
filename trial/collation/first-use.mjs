// Times the first comparison with each collation inside connections that began without one, to see
// which cost a backend pays once and which for every collation. Usage: node first-use.mjs <server>
import { connect } from './postgres.mjs'

const server = process.argv[2]
const admin = await connect(server)
await admin.query("CREATE DATABASE firstuse TEMPLATE template0 LOCALE_PROVIDER icu ICU_LOCALE 'und' LOCALE 'C'")
const setup = await connect(server, 'firstuse')
for (const [name, locale] of [['tag', 'und-u-ka-shifted'], ['other tag', 'und-u-ks-level2'], ['keywords', 'und']]) await setup.query(`CREATE COLLATION "${name}" (provider = icu, locale = '${locale}')`)
await setup.query(`CREATE COLLATION "rules" (provider = icu, locale = 'und', rules = '[alternate shifted]')`)
await setup.query(`UPDATE pg_collation SET colllocale = '@colAlternate=shifted' WHERE collname = 'keywords'`)
await setup.end()
const middle = list => list.sort((a, b) => a - b)[list.length >> 1].toFixed(2)
for (const names of [['keywords', 'tag', 'other tag', 'rules'], ['other tag', 'tag', 'keywords', 'rules'], ['rules', 'keywords', 'tag', 'other tag']]) {
  const times = names.map(() => [])
  for (let round = 0; round < 100; round++) {
    const client = await connect(server, 'firstuse')
    await client.query(`SELECT 'a' < 'b' COLLATE "und-x-icu"`)
    for (const [i, name] of names.entries()) {
      const start = performance.now()
      await client.query(`SELECT 'a' < 'b' COLLATE "${name}"`)
      times[i].push(performance.now() - start)
    }
    await client.end()
  }
  console.log(names.map((name, i) => `${name} ${middle(times[i])} ms`).join(', then '))
}
await admin.end()
