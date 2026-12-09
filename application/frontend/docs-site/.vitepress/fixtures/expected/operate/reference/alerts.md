---
title: "Alerts"
---

# Alerts

Every rule in [alert-rules.yml](../../../../deploy/alert-rules.yml), linked to the section that says what to do.

## Readiness

| Alert | Severity | For | Summary |
|---|---|---|---|
| [FiatlessTargetDown](../alerts/readiness.md#fiatlesstargetdown) | `page` | `5m` | Prometheus cannot scrape the replica `<instance>`. |
| [Watchdog](../alerts/readiness.md#watchdog) | `watchdog` |  | The pipeline is alive; `<value>` is always one. |

## Webhooks

| Alert | Severity | For | Summary |
|---|---|---|---|
| [OutboxNotDraining](../alerts/webhooks.md#outboxnotdraining) | `page` | `10m` | The outbox is not draining \| integrators wait. |
