// Records what happens to each TCP socket, so a failed write shows who closed it and when.
const net = require('node:net')
const history = new WeakMap()
let n = 0
const note = (s, what) => {
  if (!history.has(s)) history.set(s, { id: ++n, events: [] })
  history.get(s).events.push(`${performance.now().toFixed(2)} ${what}`)
}
const proto = net.Socket.prototype
const connect = proto.connect
proto.connect = function (...a) {
  for (const e of ['connectionAttempt', 'connectionAttemptFailed', 'connectionAttemptTimeout']) this.on(e, (ip, port, family, err) => note(this, `${e} ${ip}:${port} ${err ? err.code : ''}`))
  this.on('connect', () => note(this, `connect local=${this.localPort} remote=${this.remoteAddress}`))
  this.on('end', () => note(this, 'end (peer closed)'))
  this.on('close', e => note(this, 'close ' + e))
  this.on('error', e => {
    note(this, 'error ' + e.code)
    if (e.code === 'EPIPE' || e.code === 'ECONNRESET') process.stderr.write(`TRACE socket ${history.get(this).id}\n  ${history.get(this).events.join('\n  ')}\n`)
  })
  return connect.apply(this, a)
}
const generic = proto._writeGeneric
proto._writeGeneric = function (writev, data, enc, cb) {
  const text = writev ? data.map(d => String(d.chunk)).join('') : String(data)
  note(this, `write ${JSON.stringify(text.slice(0, 70))}`)
  return generic.call(this, writev, data, enc, cb)
}
const final = proto._final
proto._final = function (cb) { note(this, 'shutdown by client'); return final.call(this, cb) }
const end = proto.end
proto.end = function (...a) { note(this, 'end() by client'); return end.apply(this, a) }
const destroy = proto._destroy
proto._destroy = function (e, cb) { note(this, 'destroy by client ' + (e ? e.code : '')); return destroy.call(this, e, cb) }
