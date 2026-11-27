import { test } from 'node:test'
import assert from 'node:assert/strict'
import { createHmac } from 'node:crypto'
import { readFileSync } from 'node:fs'
import { verifyFiatlessSignature as verify } from './verify.mjs'

// Signed by the backend's real signer; a Go test keeps it current.
const vector = JSON.parse(readFileSync(
  new URL('../../../../backend/api/webhook-signature-vector.json', import.meta.url),
))
const { secret, headers, now } = vector
const body = Buffer.from(vector.body)
const t = Number(headers['webhook-timestamp'])
const key = Buffer.from(secret.slice('whsec_'.length), 'base64')

const fails = (message, ...args) => assert.throws(() => verify(...args), { message })
const sign = (id, timestamp) => `v1,${createHmac('sha256', key).update(`${id}.${timestamp}.`).update(body).digest('base64')}`

test('accepts the vector and returns its event', () => {
  assert.equal(verify(secret, headers, body, now).id, JSON.parse(vector.body).id)
})

test('rejects a changed body, before looking at its time', () => {
  const changed = Buffer.concat([body, Buffer.from(' ')])
  fails('signature mismatch', secret, headers, changed, now)
  fails('signature mismatch', secret, headers, changed, t + 301)
})

test('rejects a stale time, and both edges of the window pass', () => {
  fails('signature expired', secret, headers, body, t + 301)
  fails('signature expired', secret, headers, body, t - 301)
  assert.ok(verify(secret, headers, body, t + 300))
  assert.ok(verify(secret, headers, body, t - 300))
})

test('rejects a moved timestamp or another id', () => {
  fails('signature mismatch', secret, { ...headers, 'webhook-timestamp': String(t + 1) }, body, now)
  fails('signature mismatch', secret, { ...headers, 'webhook-id': '00000000-0000-4000-8000-000000000000' }, body, now)
})

test('accepts a list where one v1 entry matches, and no other version', () => {
  const signature = headers['webhook-signature']
  assert.ok(verify(secret, { ...headers, 'webhook-signature': `v1,c2lnbmVkIHdpdGggdGhlIG9sZCBzZWNyZXQ= ${signature}` }, body, now))
  fails('signature mismatch', secret, { ...headers, 'webhook-signature': signature.replace(/^v1,/, 'v2,') }, body, now)
})

test('rejects the whole secret string as the key, the scheme before Standard Webhooks', () => {
  const old = createHmac('sha256', secret).update(`${t}.300.`).update(body).digest('hex')
  fails('signature mismatch', secret, { ...headers, 'webhook-signature': `v1,${old}` }, body, now)
})

test('reads the clock in seconds when now is omitted', () => {
  const fresh = String(Math.floor(Date.now() / 1000))
  const id = headers['webhook-id']
  assert.ok(verify(secret, { ...headers, 'webhook-timestamp': fresh, 'webhook-signature': sign(id, fresh) }, body))
  fails('signature expired', secret, headers, body)
})

test('rejects a request missing a header', () => {
  for (const name of ['webhook-id', 'webhook-timestamp', 'webhook-signature']) {
    const stripped = { ...headers }
    delete stripped[name]
    fails('malformed signature', secret, stripped, body, now)
  }
  fails('malformed signature', secret, undefined, body, now)
})
