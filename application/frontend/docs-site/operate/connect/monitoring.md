---
title: "Monitoring"
external: [credentials_file, metrics_path]
---

# Monitoring

Fiatless reports its health and ships Prometheus alert rules. It notifies nobody itself: the Prometheus and
Alertmanager, or Grafana, that you run send the alerts.

## What Fiatless exposes {#endpoints}

| Endpoint | Answers | Key |
|---|---|---|
| `GET /livez` | 200 while the api serves. An outage of the database or a node does not fail it | None |
| `GET /readyz` | 200 `ready`, or 503 `starting` or `degraded`. Without a key it shows each check's name and status; with one, also why a check failed | `admin:metrics`, optional |
| `GET /api/v1/admin/metrics` | Every metric, in Prometheus's text format. When a part cannot be read, the whole scrape answers 503 | `admin:metrics` |

Route merchant traffic on `/livez`, and alert on `/readyz`: one network waiting on its node makes `/readyz` answer 503
while the API still serves every merchant call.

The api logs one JSON object a line. It names a node by its host, never by its URL.

## A key for the scraper {#metrics-key}

Give the scraper a key of its own, with the `admin:metrics` scope alone:

```sh
umask 077
openssl rand -hex 32 | tr -d '\n' > fiatless-metrics-key
sha256sum < fiatless-metrics-key | cut -d' ' -f1
```

Add the digest it prints to `API_AUTH_KEYS_JSON`, beside your other keys, and create the api's container again:

```json
[{"id": "prometheus", "sha256": "<the digest>", "scopes": ["admin:metrics"]}]
```

## Prometheus {#prometheus}

Download the rules, [alert-rules.yml](../../../../deploy/alert-rules.yml), save them beside your Prometheus configuration
as `fiatless-alert-rules.yml`, and load them with the scrape:

```yaml
rule_files:
  - fiatless-alert-rules.yml

scrape_configs:
  - job_name: fiatless
    metrics_path: /api/v1/admin/metrics
    scrape_interval: 30s
    authorization:
      credentials_file: /etc/prometheus/fiatless-metrics-key
    static_configs:
      - targets: ["127.0.0.1:8080"]
```

From another host, scrape through your proxy with `scheme: https`, from an address it lets reach `/api/v1/admin/`
([TLS and the proxy](tls-proxy.md#nginx)). Give each api replica a target of its own. Check the files with
`promtool check config prometheus.yml`.

What each alert means and what to do is under [Alerts](../alerts/index.md). Queries for a dashboard are in
[Dashboard](../alerts/index.md#dashboard).

## Sending alerts {#delivery}

Each rule carries a `severity`: `page` for someone on call now, `ticket` for working hours. Route both to the people who
act on them.

Route [Watchdog](../alerts/readiness.md#watchdog), which always fires, to a service outside this stack that pages you
when it stops arriving. When Prometheus or the delivery fails, only that silence says so.

Run the monitoring on another host than Fiatless. A hosted service works too: it sees counts, totals, and network and
asset ids, never an address or a key.

Watch these yourself, since the rules do not:

- `/livez` through your proxy, from another network;
- the database's disk, connections and WAL archive;
- the host's disk and memory;
- the treasuries, from outside Fiatless ([Optional services](optional-services.md#treasury-watch)).
