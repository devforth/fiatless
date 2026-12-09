# Verify signatures

<a href="https://www.standardwebhooks.com" rel="noopener"><img src="./standard-webhooks.svg" width="120" height="45" alt="Webhooks follow the Standard Webhooks spec"></a>

Every request is signed as [Standard Webhooks](https://www.standardwebhooks.com) defines, so its official libraries verify it with your endpoint's `secret` as it is. Verify before you trust the body, and reject the request when the check fails.

## With a library

The libraries take the whole `whsec_…` secret and the raw request bytes, before any JSON parsing, and refuse a request whose time is more than 5 minutes from your clock. Install one:

```sh
npm install standardwebhooks      # Node
pip install standardwebhooks      # Python
go get github.com/standard-webhooks/standard-webhooks/libraries
```

::: code-group

```js [Node]
import { Webhook } from 'standardwebhooks'

const webhook = new Webhook(process.env.FIATLESS_WEBHOOK_SECRET) // the whole whsec_… string
const event = webhook.verify(rawBody, request.headers) // throws unless the install signed it
```

```py [Python]
from standardwebhooks.webhooks import Webhook

webhook = Webhook(os.environ["FIATLESS_WEBHOOK_SECRET"])  # the whole whsec_… string
event = webhook.verify(raw_body, request.headers)  # raises unless the install signed it
```

<<< @/../../backend/internal/webhooks/standard_webhooks_test.go#library [Go]

:::

A test of the install sends a real delivery and checks it with the official Go library, and checks that the library refuses it once a byte changes, its time is stale or it is signed the way the install did before.

## The headers

| Header | Value |
|---|---|
| `webhook-id` | The event's `id`. Deduplicate on it. |
| `webhook-timestamp` | Unix time of this attempt, in seconds |
| `webhook-signature` | `v1,` and the base64 HMAC-SHA256 of this attempt. The spec allows a space-separated list; the install sends one entry. |

## Check a request by hand

Only where no library fits your language:

1. Take the raw request bytes, before any JSON parsing.
2. Take your secret without its leading whsec_, and decode the rest from base64: those bytes are the key.
3. Compute HMAC-SHA256 over `<webhook-id>.<webhook-timestamp>.` followed by the raw bytes, and encode it in base64.
4. Compare it in constant time with each space-separated entry of `webhook-signature` that starts with `v1,`; one must match.
5. Reject the request when `webhook-timestamp` is more than 5 minutes from your clock, in either direction.

A retry is signed again when it is sent, with a new `webhook-timestamp`, so it passes these checks. Deduplicate on the event `id`, never on the signature.

::: code-group

<<< @/examples/webhooks/verify.mjs [Node]

<<< @/examples/webhooks/verify.py [Python]

<<< @/../../backend/internal/webhooks/docs_vector_test.go#verify [Go]

:::

The Node and Python functions raise an error unless the request is genuine, and return the parsed event.

## Test your code

The real signer produced this request. Your code must accept it at its `"now"`, and reject it once any byte of the body changes. To try a live request, call `sendWebhookTestEvent`: it sends one `endpoint.test` event to your endpoint, signed like every event.

<<< @/../../backend/api/webhook-signature-vector.json

## Rotate the secret

`rotateWebhookEndpointSecret` returns a new `secret`, and the old one stops signing at once; the install signs with one secret at a time. A delivery already on its way when you rotate the secret, or disable the endpoint, can still arrive up to 2 × {{ facts.webhook_timeout_s }} s later, signed with the old one. Until your server uses the new one, deliveries fail its check and are retried. Rotate also when you have lost the secret: no call returns an endpoint's current one, and registering its URL again answers without it.

An endpoint's secret derives from the install's own signing key and the endpoint's id. So an endpoint registered anew, as after the install moves to a new database, has a new id and a new secret: every receiver needs the new one ([A new database](../operate/install/deploy.md#new-database)).

::: danger
Anyone who holds the `secret` can sign events your server will trust. Keep it out of logs and source code. Any key with `webhooks:manage` can rotate it and receive the new one, so keep that scope with the service that holds the secret, and read a payment with `getTransaction` before you credit it.
:::
