---
title: "TLS and the proxy"
external: [real_ip_header, set_real_ip_from]
---

# TLS and the proxy

Fiatless serves plain HTTP on two loopback ports. A proxy you run in front of them is the only way in.

| Port | Serves | For |
|---|---|---|
| 8080, the api | `/api/v1/`, `/livez`, `/readyz` and the icons under `/static/` | Your backend and your monitoring |
| 3500, the console | Everything under `/admin`, and two addresses where [an AI client](ai-clients.md) finds the sign-in | Your people |

## What the proxy must do {#requirements}

| The proxy | Without it |
|---|---|
| Ends TLS for both names | Keys and sessions cross the network in the clear |
| Sends `X-Forwarded-Proto: https` to the console | The console's cookie is not marked `Secure`, and browsers are not told to stay on HTTPS |
| Writes the client's address into one header, replacing what the client sent. Name that header in `ADMINFORTH_CLIENT_IP_HEADER` | The console's sign-in limits and audit rows see the proxy, or an address the client made up |
| Passes `Host` as the browser sent it, and the websocket upgrade | Console pages change only when reloaded |
| Limits requests per client address | Nothing does: the api has no rate limit |
| Lets only your backend and your own network reach the api, and only your people reach the console | A leaked key works from anywhere |

The routes that take an operator scope (`admin:chains`, `admin:metrics`, `admin:sweep`) and `/readyz` are for your own
network only. The [operator reference](../reference/http.md) names each route's scope.

## An nginx example {#nginx}

Replace the two names, the certificate paths and three addresses: `203.0.113.10` is your backend, which alone may
request payouts; `10.0.0.0/8` is your own network, for monitoring and the operator routes; `198.51.100.0/24` is your
people, who alone reach the console.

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

Then set `ADMINFORTH_CLIENT_IP_HEADER=X-Real-IP` on the console. The rates are a starting point: raise the api's for a
busy backend.

## Check it {#verify}

```sh
# From your people's network:
curl -s -D - -o /dev/null https://console.example.com/admin | grep -i strict-transport-security   # max-age=31536000
# From anywhere else:
curl -s -o /dev/null -w '%{http_code}\n' https://pay.example.com/livez         # 200
curl -s -o /dev/null -w '%{http_code}\n' https://pay.example.com/readyz        # 403
curl -s -o /dev/null -w '%{http_code}\n' https://pay.example.com/api/v1/key    # 403
curl -s -o /dev/null -w '%{http_code}\n' https://console.example.com/admin     # 403
```

### From outside {#from-outside}

From a host outside your network, call the server's own public address, IPv6 included. Nothing else may answer:

```sh
curl -m 5 http://<public address>:8080/livez    # fails to connect
curl -m 5 http://<public address>:3500/admin    # fails to connect
curl -m 5 -k https://<public address>/          # fails at the TLS handshake
nc -z -w 5 <database address> 5432              # fails: nothing answers
```

## Rare cases {#rare-cases}

### A CDN or load balancer in front {#cdn}

Keep the api off a CDN, and reach the console over a VPN rather than through one. If one still sits in front of your
proxy:

- Let only its address ranges reach the origin's port 443.
- Take the client's address from its header for those ranges only: in nginx, `real_ip_header` its header and
  `set_real_ip_from` each range, never `0.0.0.0/0`.
- Keep `ADMINFORTH_CLIENT_IP_HEADER` on the header your own proxy writes.
