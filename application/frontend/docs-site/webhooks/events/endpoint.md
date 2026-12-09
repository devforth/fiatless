---
title: "Test event"
---

# Test event

Every `endpoint.*` event: the fields its `data` can carry, then each event with an example from the catalog.

## Shared data {#data}

| Field | Type | Note |
|---|---|---|
| `endpoint_id` | uuid | The endpoint the test was sent to. |

## endpoint.test {#endpoint.test}

Sent by sendWebhookTestEvent to the one endpoint it names, whatever the endpoint's events, signed and retried like every event. It says nothing about money; answer 2xx once your signature check passes.

<p class="fl-caption">Example · from the catalog</p>

```json
{
  "id": "b3d31a6a-35d9-5401-951d-942a7cbf54f2",
  "type": "endpoint.test",
  "occurred_at": "2026-12-09T07:41:52.380422Z",
  "data": {
    "endpoint_id": "0b6f3a52-7c1d-4a8e-9f10-2d3c4b5a6e7f"
  }
}
```
