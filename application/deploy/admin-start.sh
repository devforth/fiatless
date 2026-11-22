#!/bin/sh

# DATABASE_URL, MODE and ADMINFORTH_SECRET are admitted by runtimeAdmission.ts
# on startup (index.ts calls readAdminRuntimeConfig before connecting), so this
# entrypoint only sets the runtime defaults and hands over.
cd /code/

export NODE_ENV="${NODE_ENV:-production}"

# package.json's prod script without npm, which would want a writable home.
exec ./node_modules/.bin/tsx index.ts
