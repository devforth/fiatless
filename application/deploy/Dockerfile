# syntax=docker/dockerfile:1.7

ARG GO_VERSION=1.26.4
ARG NODE_VERSION=22.22.2
ARG ALPINE_VERSION=3.23
ARG POSTGRES_IMAGE_TAG=18.4-alpine3.23

FROM golang:${GO_VERSION}-alpine3.23 AS backend-builder

WORKDIR /src

# A few blockchain dependencies use CGO-backed implementations.
RUN apk add --no-cache build-base git linux-headers

COPY application/backend/go.mod application/backend/go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download

COPY application/backend/ ./
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=1 go build -trimpath -ldflags="-s -w" -o /out/fiatless ./cmd/fiatless

FROM node:${NODE_VERSION}-alpine3.23 AS admin-builder

ENV CI=true
WORKDIR /code

COPY application/frontend/admin-app/package.json application/frontend/admin-app/package-lock.json ./
RUN --mount=type=cache,target=/root/.npm npm ci

COPY application/frontend/admin-app/api ./api
COPY application/frontend/admin-app/custom ./custom
COPY application/frontend/admin-app/resources ./resources
# A glob, not an enumerated list: package.json's "test" script runs every
# *.test.ts at this level by explicit path, and go test -run taught this repo
# (docs/V1-DEFINITION-OF-DONE.md, ci.yml) that a runner given an explicit path
# that doesn't exist skips it silently rather than failing. An enumerated COPY
# list is exactly that trap in Dockerfile form -- it previously listed source
# files but not roles.test.ts/consoleAudit.test.ts, so the image ran 26 of the
# 42 tests package.json declares and reported success. The glob makes the next
# top-level *.ts file (source or test) ship without a Dockerfile edit.
COPY application/frontend/admin-app/*.ts application/frontend/admin-app/tsconfig.json ./
RUN npm run build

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
# The image, not the orchestrator, owns the liveness definition: a deployment
# that forgets to declare a probe still gets one. /readyz is the schema/task
# readiness endpoint, so an image that starts but cannot serve money paths is
# reported unhealthy rather than "running".
HEALTHCHECK --interval=10s --timeout=3s --start-period=30s --retries=3 \
    CMD wget -q -O /dev/null "http://127.0.0.1:${PORT:-8080}/readyz" || exit 1
ENTRYPOINT ["/app/fiatless"]

# The standalone admin image uses the exact Node release used for bundling.
FROM node:${NODE_VERSION}-alpine3.23 AS admin-runtime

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

FROM migrate/migrate:v4.18.3 AS migrate-cli

# Development/demo convenience image: PostgreSQL, API and admin under
# Supervisor. Production deployments should use api-runtime and admin-runtime
# with PostgreSQL as a separate service.
FROM postgres:${POSTGRES_IMAGE_TAG} AS demo

RUN apk add --no-cache ca-certificates curl libgcc libstdc++ supervisor tzdata \
    && addgroup -S fiatless \
    && adduser -S -G fiatless -h /home/fiatless fiatless \
    && addgroup -S adminforth \
    && adduser -S -G adminforth -h /home/adminforth adminforth

# Keep the demo runtime on the same pinned Node toolchain as the admin build.
COPY --from=admin-builder /usr/local/ /usr/local/
COPY --from=migrate-cli /usr/local/bin/migrate /usr/local/bin/migrate

WORKDIR /app
COPY --from=backend-builder --chown=fiatless:fiatless /out/fiatless ./fiatless
COPY --from=backend-builder --chown=fiatless:fiatless /src/static ./static
COPY --from=backend-builder /src/migrations ./migrations
COPY --from=admin-builder --chown=adminforth:adminforth /code/ /code/

COPY application/deploy/run.sh /run.sh
COPY application/deploy/init-db.sh /init-db.sh
COPY application/deploy/bootstrap-db-roles.sh /bootstrap-db-roles.sh
COPY application/deploy/admin-start.sh /admin-start.sh
COPY application/deploy/supervisord.conf /etc/supervisor/supervisord.conf
RUN chmod +x /run.sh /init-db.sh /bootstrap-db-roles.sh /admin-start.sh

VOLUME ["/var/lib/postgresql", "/var/secrets"]

ENV WORKER_COUNT=1
EXPOSE 8080 3500

CMD ["/run.sh"]
