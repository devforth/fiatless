---
title: "Build the images"
external: [jq]
---

# Build the images

Build the image of a release yourself, pin it by digest, scan it, and check the production contract before you deploy
it. Until the project publishes its image, building it is how you get one.

## Build {#build}

From the repository's root, at the release's commit:

```sh
docker build --target omnibus --file application/deploy/Dockerfile --tag fiatless:<version> .
```

The one target, `omnibus`, is every part of Fiatless: PostgreSQL {{ facts.postgres_floor }}, the api with its
migrations, and the console with its pages already built, so a start downloads and builds nothing. Its base images are
pinned by digest. It builds for `linux/amd64` and `linux/arm64`: CI starts the `linux/amd64` image on every change, and a
release starts each platform's image on a runner of that platform before it publishes it.

What the image runs is chosen by its command:

| Command | Runs |
|---|---|
| none | Everything: PostgreSQL on the volume, `fiatless migrate`, the api and the console ([The one image](deploy.md#one-image)) |
| `api` | The api alone, under the image's start script (the production composition runs `/app/fiatless` itself, with no command) |
| `console` | The console alone |
| `reset-database-password` | A new password for the image's own database's superuser, on a stopped install's volume that lost it ([Change a secret](../connect/secrets.md#rotate)) |
| `migrate ...` or any other `fiatless` command | That command ([Run a command](deploy.md#commands)) |

## Pin it {#pin}

Push the image to your own registry and deploy it by digest, never by tag alone: a tag can be moved, a digest cannot.
Write the digest down for the rollback before you deploy.

```sh
docker tag fiatless:<version> <registry>/fiatless:<version>
docker push <registry>/fiatless:<version>
docker buildx imagetools inspect <registry>/fiatless:<version>
```

The last command prints the digest: the production composition takes
`FIATLESS_IMAGE=<registry>/fiatless:<version>@sha256:<digest>`.

## Scan it {#scan}

CI scans every image it builds with Trivy, for known vulnerabilities, and writes its SBOM with Syft. Run the same on
the image you deploy, and keep the SBOM with the release's records:

```sh
docker run --rm -v /var/run/docker.sock:/var/run/docker.sock ghcr.io/aquasecurity/trivy:<version> \
  image --scanners vuln --severity HIGH,CRITICAL fiatless:<version>
docker run --rm -v /var/run/docker.sock:/var/run/docker.sock -v "$PWD/sbom:/sbom" anchore/syft:<version> \
  docker:fiatless:<version> -o spdx-json=/sbom/fiatless.spdx.json
```

Pin each scanner's own image by digest too: it gets the Docker socket.

## Check the contract {#contract}

The repository holds its half of a production deployment, and a script checks it:

| File | Role |
|---|---|
| `application/deploy/production/compose.yml` | The reference composition: its services, the migrate job, their order |
| `application/deploy/production/production.env.reference` | Every value you supply, and the shape each must have |
| `application/deploy/production/fixture.env` | Made-up inputs that let the composition render offline in CI. Never deploy it |
| `scripts/release/verify-production-contract.sh` | Checks all of the above, offline, and fails when the contract is broken |

```sh
scripts/release/verify-production-contract.sh              # check
scripts/release/verify-production-contract.sh --self-test  # prove it can fail
```

Both run offline with no credentials, and need `jq`, Docker Compose 2.40.3 or later and a Docker Engine 28.0.0 or
later to ask; each names a tool that is missing or older. Run the check against the Engine that runs Fiatless. The
check covers, among the rest: the migration set and its checksums; that each part runs non-root
and read-only; that no test or demo credential and no seed phrase reaches a production file; that every secret is an
input, never a value; that nothing is published off loopback; and that no command on these pages prints the whole
render of the composition, which would inline every secret. A green run says the contract is intact, not that a
production system exists: the registry, the secret store, the backups and their restore test are yours to check.
