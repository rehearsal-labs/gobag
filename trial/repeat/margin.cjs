// For each heartbeat of pg-boss's LISTEN connection, records in milliseconds: by how much its answer
// beat the answer to the next statement that moves the test clock (negative: it lost), how long the
// heartbeat took, and how long that statement took.
const { appendFileSync } = require('node:fs')
const pg = require(require.resolve('pg', { paths: [process.cwd()] }))
const query = pg.Client.prototype.query
let open = null
const answered = (mine, key) => {
  mine[key] = performance.now()
  if (!mine.beat || !mine.tick) return
  if (open === mine) open = null
  appendFileSync(process.env.MARGIN_FILE, [mine.tick - mine.beat, mine.beat - mine.start, mine.tick - mine.sent].map(n => n.toFixed(3)).join(' ') + '\n')
}
pg.Client.prototype.query = function (...args) {
  const text = typeof args[0] === 'string' ? args[0] : args[0] && args[0].text
  let mine, key
  if (typeof text === 'string' && text.includes('pg_listening_channels')) {
    mine = open = { start: performance.now() }
    key = 'beat'
  } else if (open && !open.sent && /^\s*UPDATE \S+ SET now = to_timestamp/.test(text)) {
    mine = open
    mine.sent = performance.now()
    key = 'tick'
  }
  const last = args.length - 1
  if (mine && typeof args[last] === 'function') {
    const callback = args[last]
    args[last] = function (...a) { answered(mine, key); return callback.apply(this, a) }
  }
  const result = query.apply(this, args)
  if (mine && result && typeof result.then === 'function') result.then(() => answered(mine, key), () => {})
  return result
}
