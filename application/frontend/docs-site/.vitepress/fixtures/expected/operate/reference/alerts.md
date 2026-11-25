---
title: "Alerts"
---

# Alerts

Every rule in [alert-rules.yml](/operate/downloads/alert-rules.yml), linked to the section that says what to do.

## Readiness

| Alert | Severity | For | Summary |
|---|---|---|---|
| [FiatlessTargetDown](/operate/alerts/readiness#fiatlesstargetdown) | `page` | `5m` | Prometheus cannot scrape the replica `<instance>`. |
| [Watchdog](/operate/alerts/readiness#watchdog) | `watchdog` |  | The pipeline is alive; `<value>` is always one. |

## Webhooks

| Alert | Severity | For | Summary |
|---|---|---|---|
| [OutboxNotDraining](/operate/alerts/webhooks#outboxnotdraining) | `page` | `10m` | The outbox is not draining \| integrators wait. |
