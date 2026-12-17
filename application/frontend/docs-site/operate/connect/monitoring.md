---
title: "Monitoring"
external: [credentials_file, metrics_path]
---

# Monitoring

Fiatless reports its health and its backlogs, and ships Prometheus alert rules that read them. It notifies nobody by
itself: no email, chat message or page leaves an install unless the Prometheus and Alertmanager, or Grafana, that you
run send it ([Who is told](../security/index.md#notifications)).

## What Fiatless exposes {#endpoints}

| Endpoint | Answers | Key |
|---|---|---|
| `GET /livez` | 200 while the api serves. It asks nothing of the database or the nodes: an outage of either never fails a liveness check, so nothing restarts the api in the middle of a payout. | None |
| `GET /readyz` | 200 `ready`, or 503 `starting` or `degraded`, with its checks: `database`, `schema`, `chains`, `tasks` and `money_lanes`. Without a key each check shows its name and status; a key with `admin:metrics` also reads each check's detail, such as why it failed. | Optional |
| `GET /api/v1/admin/metrics` | Every metric, in Prometheus's text format, read from the database at most once every 5 seconds. When any part of it cannot be read, the whole scrape answers 503 `# metrics unavailable` rather than a partial one, which would read a missing backlog as none, and the api logs `the metrics scrape failed` with the reason. | `admin:metrics` |

The image's own health check asks `/livez`: a network left out keeps the container healthy and `/readyz` degraded.
The production composition's api runs none: watch its `/livez` from your TLS terminator or Prometheus
([What it guarantees](../install/deploy.md#guarantees)).

The api logs one JSON object per line to its standard output, and a refusal at start as one plain line to its
standard error; the console and the image's start write plain lines. No line of the api's standard output passes
16 KiB, past which Docker splits a line into parts: a longer one is replaced by one with the message `log line cut`,
its size in bytes and its start. Its standard error, the refusal at start or a crash's panic trace, is not cut.
An error names a node by its host, never by its URL, which may carry a key. The console's log holds its first password once ([Secrets](secrets.md#first-password)).

## A key for the scraper {#metrics-key}

The scrape needs a key with the `admin:metrics` scope, which reads the metrics and the detail of `/readyz` and nothing
else. Give your scraper a key of its own with that scope alone: never the console's key, nor your backend's.

```sh
umask 077
openssl rand -hex 32 | tr -d '\n' > fiatless-metrics-key
sha256sum < fiatless-metrics-key | cut -d' ' -f1
```

Add the digest it prints to `API_AUTH_KEYS_JSON`, beside your other keys, and create the api's container again:

```json
[{"id": "prometheus", "sha256": "<the digest>", "scopes": ["admin:metrics"]}]
```

The file is for Prometheus; the api keeps only the digest. In the image, the console's own key joins the set at
start, so the set you give holds only your keys. A scrape with no key is answered 401, and one whose key lacks the
scope 403.

## Prometheus {#prometheus}

The rules are `application/deploy/alert-rules.yml` in the repository; the docs site serves that file as
[alert-rules.yml](../../../../deploy/alert-rules.yml), which the [alert reference](../reference/alerts.md) links too.
Download it, save it beside your Prometheus configuration as `fiatless-alert-rules.yml`, and load it with the scrape:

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

The target is the api's port on the same host. From another host, scrape it through your proxy instead, with
`scheme: https`, from an address the proxy lets reach `/api/v1/admin/`
([TLS and the proxy](tls-proxy.md#nginx)). Name each api replica as a target of its own. The rules need no job name:
they find Fiatless by the `fiatless_up` series it always serves. `promtool check config prometheus.yml` checks the
configuration and the rules together. This configuration was run against the image with Prometheus 3.5.0: promtool
accepted it and the rules, and the scrape answered with `up` and `fiatless_up` at 1.

What each alert means, and what to do about it, is under [Alerts](../alerts/index.md); every rule, with its severity
and how long it waits, is in the [alert reference](../reference/alerts.md). The queries for a dashboard's panels are
in [Dashboard](../alerts/index.md#dashboard).

## Sending alerts {#delivery}

Fiatless sends nothing, so this part is yours. Each rule carries a `severity`: `page` for someone on call now,
`ticket` for working hours. Route them with Alertmanager, or with Grafana's alerting, to the people who act on them.

Route [Watchdog](../alerts/readiness.md#watchdog), which always fires, to a dead man's switch outside this stack: a
service that pages you when the alert stops arriving. When Prometheus, its rules or the delivery path stop, no other
alert can reach anyone, and only Watchdog's silence says so.

| Option | Fits when | Trade-offs |
|---|---|---|
| Prometheus, Alertmanager and Grafana on a host you run | You run servers already | Nothing leaves your network. Run them on another host than Fiatless: a host that goes down takes its own monitoring with it. |
| A hosted Prometheus and alerting service | You would rather not run them | The metrics leave your network: counts of payments and payouts, today's payout totals in USD, backlogs, and network and asset ids, never an address or a key. Read the service's limits on series and alert rules. |

## What the rules do not watch {#not-watched}

The rules read what Fiatless knows of itself. Watch these besides:

- **From outside.** A check on `/livez` through your proxy, from another network: when the host is down, so is any
  monitoring on it.
- **The database.** Its disk, connections and, with point-in-time recovery, its WAL archive's lag: your provider's
  metrics, or postgres_exporter on your own server ([Database](database.md#requirements)).
- **The host.** Its disk, above all the volume of the image's own database, and its memory: node_exporter, or your
  provider's.
- **The treasuries, from outside Fiatless.** An outside watch sees an outflow even when this install cannot
  ([Optional services](optional-services.md#treasury-watch)).
