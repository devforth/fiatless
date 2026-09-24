import { test } from 'node:test'
import assert from 'node:assert/strict'
import { createHmac } from 'node:crypto'
import { readFileSync } from 'node:fs'
import { verifyFiatlessSignature as verify } from './verify.mjs'

// Signed by the backend's real signer; a Go test keeps it current.
const vector = JSON.parse(readFileSync(
  new URL('../../../../backend/api/webhook-signature-vector.json', import.meta.url),
))
const { secret, header, now } = vector
const body = Buffer.from(vector.body)
const t = Number(/(?:^|,)t=(\d+)/.exec(header)[1])
const w = Number(/(?:^|,)w=(\d+)/.exec(header)[1])

const fails = (message, ...args) => assert.throws(() => verify(...args), { message })

test('accepts the vector and returns its event', () => {
  assert.equal(verify(secret, header, body, now).id, JSON.parse(vector.body).id)
})

test('rejects a changed body, before looking at its time', () => {
  const changed = Buffer.concat([body, Buffer.from(' ')])
  fails('signature mismatch', secret, header, changed, now)
  fails('signature mismatch', secret, header, changed, t + w + 1)
})

test('rejects a stale time', () => {
  fails('signature expired', secret, header, body, t + w + 1)
})

test('rejects a widened window', () => {
  const widened = header.replace(`w=${w}`, `w=${w * 1000}`)
  assert.notEqual(widened, header)
  fails('signature mismatch', secret, widened, body, t + w + 1)
})

test('rejects a hex-decoded secret', () => {
  const decoded = Buffer.from(secret.slice('whsec_'.length), 'hex')
  assert.equal(decoded.length, 32)
  fails('signature mismatch', decoded, header, body, now)
})

test('accepts both edges of the window and nothing past them', () => {
  assert.ok(verify(secret, header, body, t + w))
  assert.ok(verify(secret, header, body, t - w))
  fails('signature expired', secret, header, body, t - w - 1)
})

test('reads the clock in seconds when now is omitted', () => {
  const fresh = Math.floor(Date.now() / 1000)
  const mac = createHmac('sha256', secret).update(`${fresh}.${w}.`).update(body).digest('hex')
  assert.ok(verify(secret, `t=${fresh},w=${w},v1=${mac}`, body))
  fails('signature expired', secret, header, body)
})

test('ignores unknown header keys', () => {
  assert.ok(verify(secret, `${header},v0=00,x`, body, now))
})

test('splits each part at its first =', () => {
  const trailing = header.replace(/v1=([0-9a-f]+)/, 'v1=$1=00')
  assert.notEqual(trailing, header)
  fails('malformed signature', secret, trailing, body, now)
})

test('rejects a header missing t, w or v1', () => {
  for (const key of ['t', 'w', 'v1']) {
    const stripped = header.split(',').filter((part) => !part.startsWith(`${key}=`)).join(',')
    assert.notEqual(stripped, header)
    fails('malformed signature', secret, stripped, body, now)
  }
  fails('malformed signature', secret, undefined, body, now)
})
