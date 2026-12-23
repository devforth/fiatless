---
title: "TLS and the proxy"
external: [real_ip_header, set_real_ip_from]
---

# TLS and the proxy

Fiatless serves plain HTTP on two ports: publish both on 127.0.0.1 only, as the production composition does, and put a
proxy you run in front of them. That proxy is the only way in, and it decides what Fiatless cannot: TLS, how fast each
client may call, and who reaches the console at all.

## The two ports {#ports}

| Port | Serves | Who needs it |
|---|---|---|
| 8080, the api (`PORT`) | `/api/v1/`, `/livez`, `/readyz`, and the icons under `/static/` | Your backend, and your monitoring |
| 3500, the console | Everything under `/admin`: its pages, its own api and its websocket, `/admin/afws`; and two addresses where [an AI client](ai-clients.md) finds the sign-in, `/.well-known/oauth-protected-resource/admin/adminapi/v1/mcp` and `/.well-known/oauth-authorization-server/admin/adminapi/v1/mcp` | Your people |

The console calls the api over its own private address, never through the proxy.

## What the proxy must do {#requirements}

| The proxy | Why | Without it |
|---|---|---|
| Ends TLS for both, with HSTS on the api's name | Keys, sessions and payout requests cross it | They cross the network in the clear. |
| Sends `X-Forwarded-Proto: https` to the console on every request | The console marks its cookies `Secure` and sends `Strict-Transport-Security` only when that header says `https` | The session cookie may travel over plain HTTP, and browsers are never told to stay on HTTPS. |
| Writes the client's address into one header on every request, replacing what the client sent, and you name that header in `ADMINFORTH_CLIENT_IP_HEADER` | The console's sign-in limits count per address, and each audit row records it | Behind a proxy on a private address, the console takes the last entry of `X-Forwarded-For`, or one of several headers a client can send itself: one client can look like many. Behind one on a public address, every client is the proxy and all share one count. The production composition refuses to start without the setting. |
| Passes `Host` as the browser sent it, and the websocket upgrade on `/admin/afws` | The console's Content-Security-Policy allows its live updates at `wss://<Host>/admin/afws` | nginx sends `Host: 127.0.0.1:3500` by default, the policy then names that address, and a browser that keeps to it blocks live updates: pages change only when reloaded. Without the upgrade there are none at all. |
| Limits requests per client address, answering 429 | The api limits nobody | One leaked key, or one busy client, calls as fast as the api answers. |
| Keeps the api to your backends and your own network, its routes that take an operator scope and `/readyz` to your own network, and the console to your people | Every route under `/api/v1/` takes a key, and only these callers hold one | A leaked key works from anywhere: an operator's changes prices, confirmations and fee ceilings, and `/readyz` tells anyone which checks fail. |
| Logs every request, with its request id and without its `Authorization` header | The api keeps no access log: of the requests it serves, it logs only those that fail inside it (`request failed`, with the request id), and records the proxy's address as each audit row's source | A caller's address is nowhere. |

The operator scopes are `admin:chains`, `admin:metrics` and `admin:sweep`. Their routes are everything under
`/api/v1/admin/`, `/api/v1/sweeps`, `/api/v1/networks/` and `/api/v1/coins/`, adding a network or a coin
(`POST /api/v1/networks`, `POST /api/v1/coins`), and a Bitcoin transaction's flow
(`/api/v1/transactions/{id}/bitcoin-flow`). The [operator reference](../reference/http.md) names each route's scope.

## What Fiatless reads from the proxy {#what-fiatless-reads}

**The api** reads no forwarded header, and does not read `Host`. Each audit row it writes records the connection's
peer, which is the proxy. It takes `X-Request-ID` when that is 1 to 128 letters, digits, dots, underscores or hyphens,
and makes its own otherwise; the id goes on each log line and audit row of the request, and back in the answer's
`X-Request-ID`. Set it at the proxy and log it there, and a line in your proxy's log finds its lines in the api's.

**The console** reads:

- `X-Forwarded-Proto`: when its first value is `https`, every cookie is marked `Secure` and each answer carries
  `Strict-Transport-Security: max-age=31536000`. Set it on every request the proxy forwards to `/admin`: the console
  shows no warning when someone signs in over plain HTTP ([Signing in, and TLS](../security/index.md#sign-in-and-tls)).
- The header `ADMINFORTH_CLIENT_IP_HEADER` names: the sign-in limits read its whole value, and audit rows its last
  comma-separated entry. A value that is not exactly one address, such as a list, reads as the proxy's own address,
  so every such sign-in shares one count. An address in a private range counts as none, so people who reach the
  console from a private network, such as a VPN, share one sign-in count per account.
- `Host`, only to name its own websocket in its Content-Security-Policy, as `wss://<Host>` behind TLS. A `Host` that is
  not a plain name, with a port or without, names none.

It makes its own request id for each request, answers it in `X-Request-ID`, and passes it to the api with each call it
makes. Its session cookie is `HttpOnly`, `SameSite=Strict` and `Path=/admin`, with no `Domain`: the browser sends it
only to the name it signed in at.

## An nginx example {#nginx}

Two names, `pay.example.com` for the api and `console.example.com` for the console, each with its certificate, from
an ACME client such as certbot or from your own CA. Replace the names, the certificate paths and three addresses:
`203.0.113.10`, your backend, which alone may request payouts; `10.0.0.0/8`, your own network, for monitoring and the
operator routes; `198.51.100.0/24`, your people, who alone reach the console.

```nginx
# /etc/nginx/conf.d/fiatless.conf: TLS in front of the two loopback ports.

# The api limits nobody: each client address gets these.
limit_req_zone $binary_remote_addr zone=fiatless_api:10m rate=20r/s;
limit_req_zone $binary_remote_addr zone=fiatless_sign_in:10m rate=1r/s;
limit_req_status 429;

# Each request with the id the api or the console answered it under, and no Authorization header.
log_format fiatless '$remote_addr [$time_local] "$request" $status $body_bytes_sent $request_time '
                    '"$http_user_agent" $upstream_http_x_request_id';

map $http_upgrade $connection_upgrade {
    default upgrade;
    ''      close;
}

# A name you did not configure gets no answer.
server {
    listen 443 ssl default_server;
    ssl_reject_handshake on;
}
server {
    listen 80 default_server;
    return 444;
}
server {
    listen 80;
    server_name pay.example.com console.example.com;
    return 301 https://$host$request_uri;
}

# The api, for your backends and your own network.
server {
    listen 443 ssl;
    server_name pay.example.com;
    ssl_certificate     /etc/nginx/tls/pay.example.com.pem;
    ssl_certificate_key /etc/nginx/tls/pay.example.com.key;
    access_log /var/log/nginx/fiatless.log fiatless;
    add_header Strict-Transport-Security "max-age=31536000" always;
    proxy_set_header X-Request-ID $request_id;
    limit_req zone=fiatless_api burst=40 nodelay;

    # Every route takes a key, and only your backend and your own network hold one.
    location /api/v1/ {
        allow 203.0.113.10;
        allow 10.0.0.0/8;
        deny all;
        proxy_pass http://127.0.0.1:8080;
    }
    # Payouts are requested from your backend's addresses only, however the path is spelled.
    location ^~ /api/v1/payouts {
        limit_except GET {
            allow 203.0.113.10;
            deny all;
        }
        allow 203.0.113.10;
        allow 10.0.0.0/8;
        deny all;
        proxy_pass http://127.0.0.1:8080;
    }
    # The routes that take an operator scope, from your own network only.
    location ~ ^/api/v1/(admin/|sweeps|networks/|coins/|transactions/[^/]+/bitcoin-flow) {
        allow 10.0.0.0/8;
        deny all;
        proxy_pass http://127.0.0.1:8080;
    }
    # Adding a network or a coin is an operator's too; your backend reads them.
    location ~ ^/api/v1/(networks|coins) {
        limit_except GET {
            allow 10.0.0.0/8;
            deny all;
        }
        allow 203.0.113.10;
        allow 10.0.0.0/8;
        deny all;
        proxy_pass http://127.0.0.1:8080;
    }
    # Readiness, from your own network only.
    location = /readyz {
        allow 10.0.0.0/8;
        deny all;
        proxy_pass http://127.0.0.1:8080;
    }
    location = /livez {
        proxy_pass http://127.0.0.1:8080;
    }
    location /static/ {
        proxy_pass http://127.0.0.1:8080;
    }
    location / {
        return 404;
    }
}

# The console, for your people.
server {
    listen 443 ssl;
    server_name console.example.com;
    ssl_certificate     /etc/nginx/tls/console.example.com.pem;
    ssl_certificate_key /etc/nginx/tls/console.example.com.key;
    access_log /var/log/nginx/fiatless.log fiatless;

    allow 198.51.100.0/24;
    deny all;

    proxy_http_version 1.1;
    proxy_set_header Host $host;
    proxy_set_header X-Forwarded-Proto $scheme;
    proxy_set_header X-Real-IP $remote_addr;
    proxy_set_header Upgrade $http_upgrade;
    proxy_set_header Connection $connection_upgrade;

    location /admin {
        proxy_pass http://127.0.0.1:3500;
    }
    # Where an AI client finds the console's sign-in.
    location = /.well-known/oauth-protected-resource/admin/adminapi/v1/mcp {
        proxy_pass http://127.0.0.1:3500;
    }
    location = /.well-known/oauth-authorization-server/admin/adminapi/v1/mcp {
        proxy_pass http://127.0.0.1:3500;
    }
    location = /admin/adminapi/v1/login {
        limit_req zone=fiatless_sign_in burst=5 nodelay;
        proxy_pass http://127.0.0.1:3500;
    }
    location = / {
        return 302 /admin;
    }
}
```

Then give the console `ADMINFORTH_CLIENT_IP_HEADER=X-Real-IP`, the header this example overwrites. The example passes
`nginx -t` on nginx 1.30.8, and was run in front of the image: through it the console answered with HSTS and its
websocket allowed at `wss://console.example.com`, and at both addresses an AI client asks; a name it does not serve was
refused at the TLS handshake; calls past the burst were answered 429; and each request was logged with the id it was
answered under. Its api block was run from an address of each kind: your backend's reached the reads and payout
requests, and was refused 403 on every route that takes an operator scope, however its path was spelled; your own
network's reached the reads, the operator routes and `/readyz`, and was refused payout requests; any other address was
refused everything but `/livez` and `/static/`. The rates are a starting point: raise the api's for a busy backend,
rather than let it meet 429.

## Verify {#verify}

```sh
# From your people's network:
curl -s -D - -o /dev/null https://console.example.com/admin | grep -i strict-transport-security   # max-age=31536000
# From anywhere else:
curl -s -o /dev/null -w '%{http_code}\n' https://pay.example.com/livez         # 200
curl -s -o /dev/null -w '%{http_code}\n' https://pay.example.com/readyz        # 403
curl -s -o /dev/null -w '%{http_code}\n' https://pay.example.com/api/v1/key    # 403
curl -s -o /dev/null -w '%{http_code}\n' https://console.example.com/admin     # 403
```

In the console, a page that shows payments or payouts updates by itself when one changes.

### From outside {#from-outside}

Then check that nothing else answers. From a host outside your network, call the server's own public address, not
its names, as someone who found that address would:

```sh
curl -m 5 http://<public address>:8080/livez    # fails to connect
curl -m 5 http://<public address>:3500/admin    # fails to connect
curl -m 5 -k https://<public address>/          # fails at the TLS handshake
curl -m 5 -s -o /dev/null -w '%{http_code}\n' --resolve console.example.com:443:<public address> \
  https://console.example.com/admin             # 403
nc -z -w 5 <database address> 5432              # fails: nothing answers
```

Do it for every address the host has, IPv6 included. With a CDN or load balancer in front, the origin's address must
not connect at all ([A CDN or load balancer in front](#cdn)).

## When it fails {#when-it-fails}

| What you see | Why |
|---|---|
| Console pages change only when reloaded | The proxy drops the websocket upgrade on `/admin/afws`, or sends another `Host`: the browser's console then shows a Content-Security-Policy refusal of `wss://`, and the console's log a `CSP violation: connect-src` line. |
| The audit log names your proxy's address for every console action | `ADMINFORTH_CLIENT_IP_HEADER` is unset, or names a header the proxy does not overwrite. |
| Sign-ins from your office are held back together | Your people reach the console from private addresses, which count as none: a held-back account waits for all of them. |
| The console signs in over plain HTTP, and its answers carry no `Strict-Transport-Security` | The proxy does not send `X-Forwarded-Proto: https`. |
| Your backend meets 429 | Its rate is above the proxy's limit: raise it for your backend's address. |

## Rare cases {#rare-cases}

### A CDN or load balancer in front {#cdn}

Keep the api off a CDN: your backends call it directly. Reach the console over a VPN rather than through a CDN. Where a
CDN, a WAF or a cloud load balancer still sits in front of your proxy:

- Let only it reach the origin: firewall 443 to its published address ranges, or use its authenticated origin pull or
  a tunnel. Then [From outside](#from-outside) must find the origin's address closed.
- Take the client's address from its header for those ranges only: in nginx, `real_ip_header` its header and
  `set_real_ip_from` each of its published ranges, never `0.0.0.0/0`. Otherwise anyone who reaches the origin writes
  any address into that header: they pass your allow lists, and each sign-in looks like a new client to the console's
  limits.
- Keep `ADMINFORTH_CLIENT_IP_HEADER` on the header your proxy writes (`X-Real-IP` above), never a header of the CDN's
  that your proxy passes through as it came.

### The Host header {#host-header}

Neither part checks `Host` against a name, and neither needs to. Every api route but `/livez`, `/readyz` and
`/static/` takes a key, and `/readyz` gives each check's name and status alone without one. The console's session
cookie goes only to the name the browser signed in at, so a page that points its own name at your server (DNS
rebinding) carries no session: it reaches the sign-in page, as anyone who reaches the port does. The proxy can still
refuse a name you did not configure, as the first server in the example does.
