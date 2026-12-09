---
title: "Settings"
---

# Settings

Every setting in [production.env.reference](../../../../deploy/production/production.env.reference), by section, with the value the api takes when a setting is unset. The template says what each one does.

## Deployment inputs

| Setting | Api default | In the template |
|---|---|---|
| <span id="fiatless_api_image"></span>`FIATLESS_API_IMAGE` |  |  |

## API runtime environment

| Setting | Api default | In the template |
|---|---|---|
| <span id="mode"></span>`MODE` | `testnet` | `mainnet` |
| <span id="bsc_rps"></span>`BSC_RPS` | `10` | `25` |
| <span id="webhook_signing_key"></span>`WEBHOOK_SIGNING_KEY` |  | `'kept # whole'` |

## Admin runtime environment

| Setting | Api default | In the template |
|---|---|---|
| `MODE` | `testnet` | `mainnet` |

## Other api settings

The api reads these too; the template does not set them.

| Setting | Api default |
|---|---|
| <span id="hidden_knob"></span>`HIDDEN_KNOB` |  |
