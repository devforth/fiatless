# syntax=docker/dockerfile:1.7@sha256:a57df69d0ea827fb7266491f2813635de6f17269be881f696fbfdf2d83dda33e

# Base images by digest, which a registry cannot move; Dependabot proposes new ones (the release contract's PC11).
FROM golang:1.27.4-alpine3.24@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS backend-builder

WORKDIR /src

# A few blockchain dependencies use CGO-backed implementations.
RUN apk add --no-cache build-base git linux-headers

COPY application/backend/go.mod application/backend/go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download

COPY application/backend/ ./
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=1 go build -trimpath -ldflags="-s -w" -o /out/fiatless ./cmd/fiatless

FROM node:26.13.1-alpine3.24@sha256:6bd9ab43c0ec0190ca7b2d193906cb8b7edf6e7f4afa43ddeccd6452710bffb5 AS admin-builder

ENV CI=true
# No dependency runs an install script, here or in the SPA's own install.
ENV NPM_CONFIG_IGNORE_SCRIPTS=true
WORKDIR /code

COPY application/frontend/admin-app/package.json application/frontend/admin-app/package-lock.json ./
RUN --mount=type=cache,target=/root/.npm npm ci

COPY application/frontend/admin-app/api ./api
COPY application/frontend/admin-app/custom ./custom
COPY application/frontend/admin-app/resources ./resources
# A glob, not an enumerated list: package.json's "test" script runs every
# *.test.ts at this level by explicit path, and a runner given a missing path
# skips it silently, so an enumerated COPY would drop tests without failing.
COPY application/frontend/admin-app/*.ts application/frontend/admin-app/tsconfig.json ./
# The tests read the backend's api/ at ../../backend/api, which from /code resolves to /backend/api.
COPY application/backend/api /backend/api
# custom/readModes.test.ts opens the Tron Connect page's small-plans section and docs.yml's published URL, at
# ../../docs-site and ../../../../.github from /code/custom, which resolve to /docs-site and /.github.
COPY application/frontend/docs-site/operate/connect/tron.md /docs-site/operate/connect/tron.md
COPY .github/workflows/docs.yml /.github/workflows/docs.yml
# The SPA of each plugin set, without and with the assistant, so a start installs and builds nothing. Each keeps the
# tree it was built from for CI's audit; the working copy ships empty, for the runtime's comparison.
RUN --mount=type=cache,target=/root/.npm npm run build \
    && cp .adminforth/spa_tmp/package.json .adminforth/spa_tmp/package-lock.json .spa/console/ \
    && CONSOLE_SPA=assistant npm run bundle \
    && cp .adminforth/spa_tmp/package.json .adminforth/spa_tmp/package-lock.json .spa/assistant/ \
    && rm -rf .adminforth && mkdir .adminforth

# The standalone API image is the production-oriented backend target.
FROM alpine:3.24@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf AS api-runtime

# No home: /app and everything in it is root's, so the service cannot replace its own binary, which holds the
# migrations fiatless migrate applies.
RUN apk add --no-cache ca-certificates libgcc libstdc++ tzdata \
    && addgroup -S fiatless \
    && adduser -S -D -H -G fiatless -h /app fiatless

WORKDIR /app
COPY --from=backend-builder --chmod=0555 /out/fiatless ./fiatless
COPY --from=backend-builder --chmod=0555 /src/static ./static

USER fiatless
EXPOSE 8080
# The image owns the liveness definition so a deployment that forgets a probe
# still gets one; /readyz reports an image that cannot serve money paths as unhealthy.
HEALTHCHECK --interval=10s --timeout=3s --start-period=30s --retries=3 \
    CMD wget -q -O /dev/null "http://127.0.0.1:${PORT:-8080}/readyz" || exit 1
ENTRYPOINT ["/app/fiatless"]

# The standalone admin image uses the exact Node release used for bundling.
FROM node:26.13.1-alpine3.24@sha256:6bd9ab43c0ec0190ca7b2d193906cb8b7edf6e7f4afa43ddeccd6452710bffb5 AS admin-runtime

ENV NODE_ENV=production
WORKDIR /code
# Root's, so the console changes none of it but the SPA's working copy, which a start rewrites to compare with the
# build it serves. Not 0555: AdminForth gives each source it copies there that source's mode, then writes to it.
COPY --from=admin-builder /code/ /code/
# The Webhooks page's event catalog, which the backend's tests generate; api/webhooks.ts reads it at ../../../backend/api.
COPY application/backend/api/facts.json /backend/api/facts.json
COPY --chmod=0555 application/deploy/admin-start.sh /usr/local/bin/admin-start
RUN chown node:node /code/.adminforth && chmod 0700 /code/.adminforth

USER node
EXPOSE 3500
# AdminForth exposes no dedicated health route; the served SPA entry point is
# the cheapest signal that bundling finished and express is listening.
HEALTHCHECK --interval=15s --timeout=5s --start-period=120s --retries=3 \
    CMD wget -q -O /dev/null http://127.0.0.1:3500/admin || exit 1
ENTRYPOINT ["/usr/local/bin/admin-start"]
