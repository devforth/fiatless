#!/bin/sh

# DATABASE_URL, MODE and ADMINFORTH_SECRET are admitted by runtimeAdmission.ts
# on startup (src/index.ts calls readAdminRuntimeConfig before connecting), so this
# entrypoint only sets the runtime defaults and hands over.
cd /code/

export NODE_ENV="${NODE_ENV:-production}"

# The JavaScript the image build wrote beside each source: no transpiler runs in production.
exec node src/index.js
