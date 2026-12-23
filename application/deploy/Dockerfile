# syntax=docker/dockerfile:1.7@sha256:a57df69d0ea827fb7266491f2813635de6f17269be881f696fbfdf2d83dda33e

# Base images by digest, which a registry cannot move; Dependabot proposes new ones (the release contract's PC11).
FROM golang:1.27.5-alpine3.25@sha256:373193bcdbf03ded14f4fce730caddd5fd877bebf719d7829c50a75589e45c8d AS backend-builder

WORKDIR /src

# A few blockchain dependencies use CGO-backed implementations.
RUN apk add --no-cache build-base git linux-headers

COPY application/backend/go.mod application/backend/go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download

COPY application/backend/ ./
# A release names its tag and commit (release.yml); without them the build says dev and unknown, as fiatless version.
ARG FIATLESS_VERSION= FIATLESS_COMMIT=
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=1 go build -trimpath -o /out/fiatless -ldflags="-s -w \
        -X github.com/devforth/fiatless/application/backend/internal/buildinfo.version=${FIATLESS_VERSION} \
        -X github.com/devforth/fiatless/application/backend/internal/buildinfo.commit=${FIATLESS_COMMIT}" \
        ./cmd/fiatless

# The one image takes only its node binary.
FROM node:26.15.0-alpine3.25@sha256:df75aada7d777a1df91caffb68473c444bd6c9704280d878e6d66b4f638a58d3 AS admin-builder

ENV CI=true
# No dependency runs an install script, here or in the SPA's own install.
ENV NPM_CONFIG_IGNORE_SCRIPTS=true
# In days: AdminForth's install of the assistant's packages names versions no lock holds, and takes none younger.
ENV NPM_CONFIG_MIN_RELEASE_AGE=7
WORKDIR /code

COPY application/frontend/admin-app/package.json application/frontend/admin-app/package-lock.json ./
RUN --mount=type=cache,target=/root/.npm npm ci

COPY application/frontend/admin-app/src ./src
COPY application/frontend/admin-app/custom ./custom
COPY application/frontend/admin-app/tsconfig.json ./
# CI runs the tests, so none ships and the SPA is built from the files that do. The console runs on node: esbuild, the
# transformer tsx runs on the fly, writes each source's JavaScript beside it. Then the SPA of each plugin set, without
# and with the assistant, so a start installs and builds nothing; each keeps the tree it was built from for CI's audit.
RUN --mount=type=cache,target=/root/.npm find . -path ./node_modules -prune -o \
        \( -name '*.test.*' -o -name '*.e2e.*' \) -exec rm -- {} + \
    && find . -path ./node_modules -prune -o -name '*.ts' ! -name '*.d.ts' -print | xargs node_modules/.bin/esbuild \
        --outdir=. --outbase=. --format=esm --platform=node --target=node26 --log-level=warning \
    && npm run bundle \
    && cp .adminforth/spa_tmp/package.json .adminforth/spa_tmp/package-lock.json .spa/console/ \
    && CONSOLE_SPA=assistant npm run bundle \
    && cp .adminforth/spa_tmp/package.json .adminforth/spa_tmp/package-lock.json .spa/assistant/ \
    && rm -rf .adminforth node_modules && mkdir .adminforth

# What the console runs on, without its development tools: CI's --omit=dev audit reads all of this tree. Optional
# packages go too: --omit=dev alone keeps typescript, an optional peer of vue, which nothing at runtime loads.
FROM node:26.15.0-alpine3.25@sha256:df75aada7d777a1df91caffb68473c444bd6c9704280d878e6d66b4f638a58d3 AS console-dependencies

ENV NPM_CONFIG_IGNORE_SCRIPTS=true
WORKDIR /code
COPY application/frontend/admin-app/package.json application/frontend/admin-app/package-lock.json ./
RUN --mount=type=cache,target=/root/.npm npm ci --omit=dev --omit=optional

FROM postgres:19.0-alpine3.25@sha256:ccbaa9d38cdd48ded82d58c008539b7548dc854a5691aa1807f07f64d4104f54 AS postgres

# The one image: the api, the console and an embedded PostgreSQL, run by application/deploy/omnibus/start.sh.
FROM alpine:3.25@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc AS omnibus

COPY --from=postgres /usr/local/bin/ /usr/local/bin/
COPY --from=postgres /usr/local/lib/ /usr/local/lib/
COPY --from=postgres /usr/local/share/postgresql/ /usr/local/share/postgresql/
COPY --from=admin-builder /usr/local/bin/node /usr/local/bin/node
# PostgreSQL without its JIT and its Perl, Python and Tcl languages, which would pull in LLVM and three interpreters;
# the libraries the rest links, found as the postgres image finds them. No home: /app, /code and everything in them
# are root's, so no service can replace its own code. fiatless runs the api, and each part where it has a container of
# its own; in the one container the console runs as fiatless-console and PostgreSQL as postgres (omnibus/start.sh).
# busybox from the repository: 3.25.0's 1.38.0-r9 carries CVE-2026-124747 (wget's FTP resume), fixed in r12.
RUN rm -rf /usr/local/bin/gosu /usr/local/bin/docker-* /usr/local/lib/postgresql/llvmjit* \
        /usr/local/lib/postgresql/bitcode /usr/local/lib/postgresql/*plperl* /usr/local/lib/postgresql/*plpython* \
        /usr/local/lib/postgresql/pltcl* /usr/local/share/postgresql/extension/*plperl* \
        /usr/local/share/postgresql/extension/*plpython* /usr/local/share/postgresql/extension/pltcl* \
    && apk upgrade --no-cache busybox busybox-binsh ssl_client \
    && apk add --no-cache --virtual .scan scanelf \
    && apk add --no-cache bash ca-certificates libgcc libstdc++ su-exec tini tzdata \
        $(scanelf --needed --nobanner --format '%n#p' --recursive /usr/local | tr ',' '\n' | sort -u \
            | awk 'system("[ -e /usr/local/lib/" $1 " ]") == 0 { next } { print "so:" $1 }') \
    && apk del --no-network .scan \
    && addgroup -g 1000 fiatless \
    && adduser -D -H -u 1000 -G fiatless -h /var/lib/fiatless -s /sbin/nologin fiatless \
    && addgroup -g 1001 fiatless-console \
    && adduser -D -H -u 1001 -G fiatless-console -h /nonexistent -s /sbin/nologin fiatless-console \
    && addgroup -g 70 postgres \
    && adduser -D -H -u 70 -G postgres -h /nonexistent -s /sbin/nologin postgres \
    && install -d -m 0711 /var/lib/fiatless \
    && install -d -o postgres -g postgres -m 0711 /run/fiatless

# The cluster's locale, as the postgres image gives it.
ENV LANG=en_US.utf8
WORKDIR /app
# Execute-only: exec makes a process that runs it, holding no capability, not dumpable from its first instruction, so
# no process of its uid reads the seeds of the api or of a command (the release contract's PC2).
COPY --from=backend-builder --chmod=0111 /out/fiatless ./fiatless
COPY --from=backend-builder --chmod=0555 /src/static ./static
# The console's working copy of its SPA is the one thing in /code it writes. Not 0555: AdminForth gives each source it
# copies there that source's mode, then writes to it.
COPY --from=admin-builder /code/ /code/
COPY --from=console-dependencies /code/node_modules/ /code/node_modules/
# The Webhooks page's event catalog, which the backend's tests generate; src/api/webhooks.ts reads it at
# ../../../../backend/api.
COPY application/backend/api/facts.json /backend/api/facts.json
COPY --chmod=0555 application/deploy/admin-start.sh /usr/local/bin/admin-start
COPY --chmod=0555 application/deploy/omnibus/start.sh /usr/local/bin/fiatless-start
COPY --chmod=0555 application/deploy/omnibus/fiatless.sh /usr/local/bin/fiatless
COPY --chmod=0555 application/deploy/omnibus/health.sh /usr/local/bin/fiatless-health
COPY --chmod=0555 application/deploy/bootstrap-db-roles.sh /usr/local/lib/fiatless/bootstrap-db-roles.sh
RUN chown fiatless:fiatless /code/.adminforth && chmod 0700 /code/.adminforth

ENV NODE_ENV=production
# The release the console names in its sidebar; the api's own is in its binary.
ARG FIATLESS_VERSION=
ENV FIATLESS_VERSION=${FIATLESS_VERSION}
USER fiatless
EXPOSE 8080 3500
# The image owns its health check, so a deployment that forgets a probe still gets one (application/deploy/omnibus);
# the production composition turns it off for the api, whose seeds a probe would hold.
HEALTHCHECK --interval=15s --timeout=5s --start-period=300s --retries=3 CMD ["/usr/local/bin/fiatless-health"]
ENTRYPOINT ["/sbin/tini", "--", "/usr/local/bin/fiatless-start"]
