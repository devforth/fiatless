#!/bin/sh
# The local stack's one-shot secrets: what an operator supplies in production, generated on the first start into the
# fiatless_local_secrets volume and kept after, so the webhook key and the database's certificate never change under
# a running stack. Nothing here is a shipped value.
set -eu
cd /secrets
# The last file written: a start that stopped part way writes them all again.
[ -s adminforth-secret ] && exit 0
apk add --no-cache --quiet openssl
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 3650 \
    -subj "/CN=Fiatless local stack CA" -keyout ca.key -out ca.pem
openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -subj "/CN=db" -keyout db.key -out db.csr
# db for the stack's services; localhost and 127.0.0.1 for a console run on the host against the published port.
printf 'subjectAltName=DNS:db,DNS:localhost,IP:127.0.0.1\n' >db.ext
openssl x509 -req -in db.csr -CA ca.pem -CAkey ca.key -CAcreateserial -days 3650 -extfile db.ext -out db.crt
rm -f ca.key ca.srl db.csr db.ext
# PostgreSQL reads its key only when its own user (70 in the postgres image) owns it and nobody else may.
chown 70:70 db.key
chmod 0600 db.key
openssl rand -base64 32 | tr '+/' '-_' | tr -d '=\n' >webhook-signing-key
openssl rand -hex 32 >adminforth-secret
chmod 0444 ca.pem db.crt webhook-signing-key adminforth-secret
echo "generated the database CA and certificate, the webhook signing key and the console session secret"
