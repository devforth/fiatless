#!/bin/sh
# The image's health check: each service this container's entrypoint started answers. The api's /livez, never /readyz:
# one network left out must not mark a container that serves every other one unhealthy; /readyz is for alerts, load
# balancers and the demo stack's --wait.
api() { wget -q -T 4 -O /dev/null "http://127.0.0.1:${PORT:-8080}/livez"; }
console() { wget -q -T 4 -O /dev/null http://127.0.0.1:3500/admin; }

# The part this container runs is the api when /app/fiatless is PID 1 itself, as the production composition runs it,
# else the word after fiatless-start in PID 1's command line: read, never written, so a read-only container needs no
# writable path for it.
case $(tr '\0' '\n' </proc/1/cmdline | sed -n '1s|^/app/fiatless$|api|p;/fiatless-start$/{n;p;q;}') in
'') api && console ;;
api) api ;;
console) console ;;
*) exit 1 ;;
esac
