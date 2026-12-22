// The little of the Postgres protocol that the collation measurements need, so they run where no
// package can be installed.
import { createConnection } from 'node:net'

const int32 = n => { const b = Buffer.alloc(4); b.writeInt32BE(n); return b }
const text = s => Buffer.from(`${s}\0`)

// Opens a connection. ms is the time until the server says it is ready for a query.
export async function connect(url, database = 'postgres') {
  const { hostname, port, username, password } = new URL(url)
  const start = performance.now()
  const socket = createConnection({ host: hostname, port: Number(port), noDelay: true })
  const notices = []
  let held = Buffer.alloc(0), waiting, rows = [], failure
  const answered = () => new Promise((resolve, reject) => { waiting = { resolve, reject } })
  const send = (type, body) => socket.write(Buffer.concat([Buffer.from(type), int32(body.length + 4), body]))
  const fields = body => Object.fromEntries(body.toString().split('\0').filter(Boolean).map(f => [f[0], f.slice(1)]))
  socket.on('error', error => waiting?.reject(error))
  socket.on('close', () => waiting?.reject(failure ?? new Error('closed')))
  socket.on('data', data => {
    held = Buffer.concat([held, data])
    while (held.length >= 5 && held.length > held.readInt32BE(1)) {
      const type = String.fromCharCode(held[0]), end = held.readInt32BE(1) + 1, body = held.subarray(5, end)
      held = held.subarray(end)
      if (type === 'R' && body.readInt32BE(0) === 3) send('p', text(password))
      if (type === 'N') notices.push(fields(body).M)
      if (type === 'E') failure = new Error(fields(body).M)
      if (type === 'D') {
        const row = []
        for (let i = 0, at = 2; i < body.readInt16BE(0); i++) {
          const length = body.readInt32BE(at)
          row.push(length < 0 ? null : body.toString('utf8', at + 4, at + 4 + length))
          at += 4 + Math.max(length, 0)
        }
        rows.push(row)
      }
      if (type === 'Z') {
        const done = waiting, result = rows, error = failure
        rows = []; failure = undefined; waiting = undefined
        error ? done.reject(error) : done.resolve(result)
      }
    }
  })
  const ready = answered()
  const settings = Buffer.concat([int32(196608), text('user'), text(username), text('database'), text(database), Buffer.from([0])])
  socket.write(Buffer.concat([int32(settings.length + 4), settings]))
  await ready
  const ms = performance.now() - start
  return {
    ms,
    notices,
    query: sql => { const result = answered(); send('Q', text(sql)); return result },
    end: () => new Promise(resolve => { socket.on('close', resolve); send('X', Buffer.alloc(0)); socket.end() }),
  }
}
export const quote = s => `'${s.replaceAll("'", "''")}'`
