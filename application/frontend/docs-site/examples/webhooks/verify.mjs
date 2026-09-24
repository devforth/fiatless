import { createHmac, timingSafeEqual } from 'node:crypto'

// secret: the whole "whsec_…" string. rawBody: the request bytes, before any parsing.
export function verifyFiatlessSignature(secret, header, rawBody, now = Date.now() / 1000) {
  const { t, w, v1 } = Object.fromEntries(
    String(header ?? '').split(',').map((part) => {
      const [key, ...value] = part.trim().split('=')
      return [key, value.join('=')]
    }),
  )
  if (!/^\d+$/.test(t) || !/^[1-9]\d*$/.test(w) || !/^[0-9a-f]{64}$/i.test(v1)) {
    throw new Error('malformed signature')
  }
  const mac = createHmac('sha256', secret).update(`${t}.${w}.`).update(rawBody).digest()
  if (!timingSafeEqual(mac, Buffer.from(v1, 'hex'))) {
    throw new Error('signature mismatch')
  }
  if (Math.abs(now - Number(t)) > Number(w)) {
    throw new Error('signature expired')
  }
  return JSON.parse(Buffer.from(rawBody).toString('utf8'))
}
