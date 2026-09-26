# syntax=docker/dockerfile:1.7

ARG GO_VERSION=1.27.1
ARG NODE_VERSION=24.20.0
ARG ALPINE_VERSION=3.24

FROM golang:${GO_VERSION}-alpine${ALPINE_VERSION} AS backend-builder

WORKDIR /src

# A few blockchain dependencies use CGO-backed implementations.
RUN apk add --no-cache build-base git linux-headers

COPY application/backend/go.mod application/backend/go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download

COPY application/backend/ ./
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=1 go build -trimpath -ldflags="-s -w" -o /out/fiatless ./cmd/fiatless

FROM node:${NODE_VERSION}-alpine${ALPINE_VERSION} AS admin-builder

ENV CI=true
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
# spaBuildDir ships empty: the runtime refills it at start, and user node cannot create it in /code.
RUN npm run build && rm -rf .adminforth && mkdir .adminforth

# The standalone API image is the production-oriented backend target.
FROM alpine:${ALPINE_VERSION} AS api-runtime

RUN apk add --no-cache ca-certificates libgcc libstdc++ tzdata \
    && addgroup -S fiatless \
    && adduser -S -G fiatless -h /app fiatless

WORKDIR /app
COPY --from=backend-builder --chown=fiatless:fiatless /out/fiatless ./fiatless
COPY --from=backend-builder --chown=fiatless:fiatless /src/static ./static
COPY --from=backend-builder --chown=fiatless:fiatless /src/migrations ./migrations

USER fiatless
EXPOSE 8080
# The image owns the liveness definition so a deployment that forgets a probe
# still gets one; /readyz reports an image that cannot serve money paths as unhealthy.
HEALTHCHECK --interval=10s --timeout=3s --start-period=30s --retries=3 \
    CMD wget -q -O /dev/null "http://127.0.0.1:${PORT:-8080}/readyz" || exit 1
ENTRYPOINT ["/app/fiatless"]

# The standalone admin image uses the exact Node release used for bundling.
FROM node:${NODE_VERSION}-alpine${ALPINE_VERSION} AS admin-runtime

ENV NODE_ENV=production
WORKDIR /code
COPY --from=admin-builder --chown=node:node /code/ /code/
COPY application/deploy/admin-start.sh /usr/local/bin/admin-start
RUN chmod 0555 /usr/local/bin/admin-start

USER node
EXPOSE 3500
# AdminForth exposes no dedicated health route; the served SPA entry point is
# the cheapest signal that bundling finished and express is listening.
HEALTHCHECK --interval=15s --timeout=5s --start-period=120s --retries=3 \
    CMD wget -q -O /dev/null http://127.0.0.1:3500/admin || exit 1
ENTRYPOINT ["/usr/local/bin/admin-start"]

