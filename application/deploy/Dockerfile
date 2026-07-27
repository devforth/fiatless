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
COPY application/frontend/admin-app/index.ts \
    application/frontend/admin-app/bootstrapAdmin.ts \
    application/frontend/admin-app/bootstrapAdmin.test.ts \
    application/frontend/admin-app/runtimeAdmission.ts \
    application/frontend/admin-app/runtimeAdmission.test.ts \
    application/frontend/admin-app/tsconfig.json ./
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
