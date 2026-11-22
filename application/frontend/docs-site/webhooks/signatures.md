# Verify signatures

Recompute the HMAC-SHA256 in `X-Fiatless-Signature` with your endpoint's `secret`, and compare. Reject the request when the MAC differs or its time is outside the window.

## The header

`X-Fiatless-Signature: t=<unix time>,w=<window>,v1=<hex MAC>`

| Key | Value |
|---|---|
| `t=` | Unix time of this attempt, in seconds |
| `w=` | The window in seconds, now {{ facts.signature_window_s }} |
| `v1=` | The MAC, in hex |

The MAC covers `w=`, so nobody can widen the window. Ignore keys you do not know.

## Check a request

1. Take the raw request bytes, before any JSON parsing.
2. Split the header at each comma, and each part at its first `=`.
3. Compute HMAC-SHA256 over `"<t>.<w>."` followed by the raw bytes. The key is the whole `whsec_…` string, not its hex decoding.
4. Compare the result with `v1=` in constant time.
5. Reject the request when `t=` is more than `w=` seconds from your clock, in either direction.

A retry is signed again when it is sent, so it passes these checks. Deduplicate on the event `id`, never on the signature.

::: code-group

<<< @/examples/webhooks/verify.mjs [Node]

<<< @/examples/webhooks/verify.py [Python]

<<< @/../../backend/internal/webhooks/docs_vector_test.go#verify [Go]

:::

The Node and Python functions raise an error unless the request is genuine, and return the parsed event.

## Test your code

The real signer produced this request. Your code must accept it at its `"now"`, and reject it once any byte of the body changes.

<<< @/../../backend/api/webhook-signature-vector.json

## Rotate the secret

`rotateWebhookEndpointSecret` returns a new `secret`, and the old one stops signing at once. A delivery already on its way when you rotate the secret, or disable the endpoint, can still arrive up to 2 × {{ facts.webhook_timeout_s }} s later, signed with the old one. Until your server uses the new one, deliveries fail its check and are retried. Rotate also when you have lost the secret: no call returns an endpoint's current one, and registering its URL again answers without it.

::: danger
Anyone who holds the `secret` can sign events your server will trust. Keep it out of logs and source code. Any key with `webhooks:manage` can rotate it and receive the new one, so keep that scope with the service that holds the secret, and read a payment with `getTransaction` before you credit it.
:::
