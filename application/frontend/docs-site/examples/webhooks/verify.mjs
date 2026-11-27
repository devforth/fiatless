import { createHmac, timingSafeEqual } from 'node:crypto'

// Standard Webhooks' check by hand, where no library fits. secret: the whole "whsec_…" string. headers: the
// request's, by lowercase name, as Node gives them. rawBody: the request bytes, before any parsing.
export function verifyFiatlessSignature(secret, headers, rawBody, now = Date.now() / 1000) {
  const id = headers?.['webhook-id']
  const timestamp = headers?.['webhook-timestamp']
  const signatures = headers?.['webhook-signature']
  if (!id || !/^\d+$/.test(timestamp ?? '') || !signatures) {
    throw new Error('malformed signature')
  }
  const key = Buffer.from(String(secret).replace(/^whsec_/, ''), 'base64')
  const expected = createHmac('sha256', key).update(`${id}.${timestamp}.`).update(rawBody).digest()
  const matched = String(signatures).split(' ').some((entry) => {
    const [version, signature] = entry.split(',')
    const provided = Buffer.from(signature ?? '', 'base64')
    return version === 'v1' && provided.length === expected.length && timingSafeEqual(provided, expected)
  })
  if (!matched) {
    throw new Error('signature mismatch')
  }
  if (Math.abs(now - Number(timestamp)) > 300) {
    throw new Error('signature expired')
  }
  return JSON.parse(Buffer.from(rawBody).toString('utf8'))
}
