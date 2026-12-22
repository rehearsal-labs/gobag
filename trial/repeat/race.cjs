// For pg-boss's settle-retry test, records in milliseconds: how long the worker's fetch took that was
// under way when the first job was inserted, how long that insert took, how long the next connection
// took to open, and how many jobs the fetch returned (one means the race was lost).
const { appendFileSync } = require('node:fs')
const pg = require(require.resolve('pg', { paths: [process.cwd()] }))
const { connect, query } = pg.Client.prototype
const now = () => performance.now()
let fetch, insert, opened
const done = () => {
  if (!fetch?.end || !insert?.end || !opened) return
  appendFileSync(process.env.MARGIN_FILE, [fetch.end - fetch.start, insert.end - insert.start, opened].map(n => n.toFixed(3)).join(' ') + ` ${fetch.rows}\n`)
  done.written = true
}
pg.Client.prototype.connect = function (...args) {
  const start = now()
  if (insert && !opened) this.once('connect', () => { opened = now() - start; done() })
  return connect.apply(this, args)
}
pg.Client.prototype.query = function (...args) {
  const text = typeof args[0] === 'string' ? args[0] : args[0]?.text
  let mine
  if (!insert && /SKIP LOCKED/i.test(text)) mine = fetch = { start: now() }
  else if (!insert && /INSERT INTO \S+job/i.test(text)) mine = insert = { start: now() }
  const answered = result => { mine.end = now(); mine.rows = result?.rows?.length; if (!done.written) done() }
  const last = args.length - 1
  if (mine && typeof args[last] === 'function') {
    const callback = args[last]
    args[last] = function (error, result) { answered(result); return callback.call(this, error, result) }
  }
  const result = query.apply(this, args)
  if (mine && typeof result?.then === 'function') result.then(answered, () => {})
  return result
}
