#!/usr/bin/env bash
#
# verify-production-contract.sh — check the repository-owned half of the
# production contract.
#
# WHAT IT CHECKS, AND WHY EACH ONE IS HERE
#
#   PC1  the migration set is checksum-frozen and the manifest matches disk
#   PC2  the production images run non-root and declare their own health check
#   PC3  no test or default credential can reach a production-mode artifact
#   PC4  every externally supplied secret is an interface, never a value, and none mainnet needs is missing
#   PC5  mainnet transport admission is declared for ingress and every provider
#   PC6  migration is a job, rollback is a job, and images arrive as digest inputs
#   PC7  the restore contract exists and is wired to something that runs it
#   PC8  the rollback job renders an argv golang-migrate's down subcommand can parse
#   PC9  the rendered composition passes every value through a required input
#
# It reads files. It opens no network connection, needs no credential, starts
# no container and touches no deployment. Everything it inspects is in this
# repository, which is the only thing this repository can honestly assert.
#
# WHAT IT DOES NOT CHECK
#
# That any of it was deployed. Cloud topology, registry, identity provider,
# secret manager, backup service, image signatures and restore drills
# are human-owned mainnet release gates; a green run here says the contract is intact, not
# that a production system exists.
#
# USAGE
#
#   scripts/release/verify-production-contract.sh              # check this repo
#   scripts/release/verify-production-contract.sh --self-test  # prove it can fail
#
# The self-test is not optional decoration. A verifier nobody has watched fail
# is a verifier that passes an empty repository; --self-test rebuilds the
# contract in a sandbox, breaks one thing at a time, and requires the exact
# check that owns that property to be the one that fires.

set -uo pipefail

SELF=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/$(basename "${BASH_SOURCE[0]}")
ROOT=${FIATLESS_CONTRACT_ROOT:-$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)}

DEPLOY_DIR=$ROOT/application/deploy
DOCKERFILE=$DEPLOY_DIR/Dockerfile
DOCKERIGNORE=$DEPLOY_DIR/Dockerfile.dockerignore
PROD_DIR=$DEPLOY_DIR/production
PROD_COMPOSE=$PROD_DIR/compose.yml
PROD_ENV=$PROD_DIR/production.env.reference
FIXTURE_ENV=$PROD_DIR/fixture.env
LOCAL_COMPOSE=$DEPLOY_DIR/local/compose.yml
MIGRATIONS_DIR=$ROOT/application/backend/migrations
MANIFEST=$MIGRATIONS_DIR/CHECKSUMS.txt
RESTORE_SQL=$DEPLOY_DIR/restore/restore-contract.sql
RESTORE_FIXTURE=$ROOT/application/backend/internal/release/restore_contract_test.go
RESTORE_RUNBOOK=$ROOT/docs/runbooks/backup-restore-and-pitr.md

# A key whose NAME says it carries a secret. Used three ways: such a key must
# be empty in the reference, must never be a literal in the composition, and
# must be an obvious fixture in the fixture file.
SECRET_KEY_RE='(PASSWORD|PASSPHRASE|SECRET|MNEMONIC|API_KEY|KEYS_JSON|HMAC_KEY|SIGNING_KEY|TOKEN|DATABASE_URL)$'
# The same names with no anchor. Interpolating SECRET_KEY_RE into the MIDDLE of
# a larger grep -E pattern puts its `$` before a `)`, where GNU grep reads it as
# an end-of-line anchor -- so the surrounding pattern demands characters after
# end of line and can never match. Use this variant inside a bigger expression,
# SECRET_KEY_RE only for whole-key `[[ =~ ]]` tests.
SECRET_KEY_NAME_RE=${SECRET_KEY_RE%'$'}
# A key whose NAME says it carries an endpoint. Such a key declares its
# transport in the reference.
URL_KEY_RE='(NODE_URL|RPC_URL|BASE_URL)$'
# The only way to write a plaintext hop: state that it stays on a private
# network, on the line itself, where a reviewer sees it.
PRIVATE_TRANSPORT_MARKER='# fiatless:private-transport'

# Credentials this repository ships on purpose, for the testnet demo stack
# only. Every one of them must stay inside the testnet fence.
BANNED_LITERALS=(
    'fiatless-runtime-local'
    'fiatless-admin-local'
    'fiatless-schema-owner-local'
    'local-development-secret-change-me'
    'fiatless-local-admin-key'
    'fiatless-test-role'
    'a2tra2tra2tra2tra2tra2tra2tra2tra2tra2tra2s'
    '207628eb5920c122474d94eb01e4edecd3927832b14b2084ee0c19645516237d'
    'CHANGE_ME'
)

# Public test seed phrases: anyone can derive their keys, and bots drain their addresses. Matched in any
# case and spacing; pkg/utils/bip32.go lists the same phrases in the same order.
PUBLIC_PHRASES=(
    # BIP39's English test vectors (trezor/python-mnemonic and go-bip39 v1.1.0):
    'abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about'
    'legal winner thank year wave sausage worth useful legal winner thank yellow'
    'letter advice cage absurd amount doctor acoustic avoid letter advice cage above'
    'zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo wrong'
    'abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon agent'
    'legal winner thank year wave sausage worth useful legal winner thank year wave sausage worth useful legal will'
    'letter advice cage absurd amount doctor acoustic avoid letter advice cage absurd amount doctor acoustic avoid letter always'
    'zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo when'
    'abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon art'
    'legal winner thank year wave sausage worth useful legal winner thank year wave sausage worth useful legal winner thank year wave sausage worth title'
    'letter advice cage absurd amount doctor acoustic avoid letter advice cage absurd amount doctor acoustic avoid letter advice cage absurd amount doctor acoustic bless'
    'zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo vote'
    'ozone drill grab fiber curtain grace pudding thank cruise elder eight picnic'
    'gravity machine north sort system female filter attitude volume fold club stay feature office ecology stable narrow fog'
    'hamster diagram private dutch cause delay private meat slide toddler razor book happy fancy gospel tennis maple dilemma loan word shrug inflict delay length'
    'scheme spot photo card baby mountain device kick cradle pact join borrow'
    'horn tenant knee talent sponsor spell gate clip pulse soap slush warm silver nephew swap uncle crack brave'
    'panda eyebrow bullet gorilla call smoke muffin taste mesh discover soft ostrich alcohol speed nation flash devote level hobby quick inner drive ghost inside'
    'cat swing flag economy stadium alone churn speed unique patch report train'
    'light rule cinnamon wrap drastic word pride squirrel upgrade then income fatal apart sustain crack supply proud access'
    'all hour make first leader extend hole alien behind guard gospel lava path output census museum junior mass reopen famous sing advance salt reform'
    'vessel ladder alter error federal sibling chat ability sun glass valve picture'
    'scissors invite lock maple supreme raw rapid void congress muscle digital elegant little brisk hair mango congress clump'
    'void come effort suffer camp survey warrior heavy shoot primary clutch crush open amazing screen patrol group space point ten exist slush involve unfold'
    'jelly better achieve collect unaware mountain thought cargo oxygen act hood bridge'
    'renew stay biology evidence goat welcome casual join adapt armor shuffle fault little machine walk stumble urge swap'
    'dignity pass list indicate nasty swamp pool script soccer toe leaf photo multiply desk host tomato cradle drill spread actor shine dismiss champion exotic'
    'afford alter spike radar gate glance object seek swamp infant panel yellow'
    'indicate race push merry suffer human cruise dwarf pole review arch keep canvas theme poem divorce alter left'
    'clutch control vehicle tonight unusual clog visa ice plunge glimpse recipe series open hour vintage deposit universe tip job dress radar refuse motion taste'
    'turtle front uncle idea crush write shrug there lottery flower risk shell'
    'kiss carry display unusual confirm curtain upgrade antique rotate hello void custom frequent obey nut hole price segment'
    'exile ask congress lamp submit jacket era scheme attend cousin alcohol catch course end lucky hurt sentence oven short ball bird grab wing top'
    'board flee heavy tunnel powder denial science ski answer betray cargo cat'
    'board blade invite damage undo sun mimic interest slam gaze truly inherit resist great inject rocket museum chief'
    'beyond stage sleep clip because twist token leaf atom beauty genius food business side grid unable middle armed observe pair crouch tonight away coconut'
    # Development-tool defaults: Hardhat, Foundry and Anvil; Truffle; Ganache --deterministic.
    'test test test test test test test test test test test junk'
    'candy maple cake sugar pudding cream honey rich smooth crumble sweet treat'
    'myth like bonus scare over problem client lizard pioneer submit female collect'
    # Widely copied examples: the Solana cookbook, ethereum.org's ethers.js page, wallet-core's tests,
    # bitcoin_flutter's README and wallet-core's samples.
    'pill tomorrow foster begin walnut borrow virtual kick shift mutual shoe scatter'
    'announce room limb pattern dry unit scale effort smooth jazz weasel alcohol'
    'shoot island position soft burden budget tooth cruel issue economy destroy above'
    'praise you muffin lion enable neck grocery crumble super myself license ghost'
    'ripple scissors kick mammal hire column oak again sun offer wealth tomorrow wagon turn fatal'
)

FAILURES=0

fail() {
    local id=$1
    shift
    printf 'FAIL %s  %s\n' "$id" "$*" >&2
    FAILURES=$((FAILURES + 1))
}

# note prints a success line only when this check added no failures. Its caller
# records $FAILURES on entry; a check that reported a problem must not also
# claim the property it just found broken.
note() {
    [[ $FAILURES -eq $3 ]] || return 0
    printf 'ok   %s  %s\n' "$1" "$2"
}

# compose_body blanks comments out of the production composition, keeping line
# numbers intact. A comment cannot inject a default or a credential, and prose
# that quotes the very patterns these checks ban must not trip them.
compose_body() { sed -E 's/^[[:space:]]*#.*$//; s/[[:space:]]+#.*$//' "$PROD_COMPOSE"; }

require_file() {
    local id=$1 path=$2
    if [[ ! -f $path ]]; then
        fail "$id" "missing required file ${path#"$ROOT"/}"
        return 1
    fi
    return 0
}

# env_value strips a trailing comment and surrounding whitespace from an
# assignment line's value.
env_value() {
    local value=${1#*=}
    value=$(printf '%s' "$value" | sed -E 's/[[:space:]]+#.*$//; s/^[[:space:]]+//; s/[[:space:]]+$//')
    printf '%s' "$value"
}

# ---------------------------------------------------------------------------
# PC1 — the migration set is frozen
# ---------------------------------------------------------------------------
check_migration_manifest() {
    local entered=$FAILURES
    require_file PC1 "$MANIFEST" || return

    local recorded output
    recorded=$(grep -cE '^[0-9a-f]{64}  ' "$MANIFEST")
    if [[ $recorded -eq 0 ]]; then
        fail PC1 "$MANIFEST records no migrations, so it freezes nothing"
        return
    fi

    if ! output=$(cd "$MIGRATIONS_DIR" && sha256sum -c CHECKSUMS.txt 2>&1); then
        fail PC1 "the migration manifest no longer matches the files on disk. An applied
     version is immutable: 'migrate up' never re-runs it, so an edited migration gives an
     upgraded database a different schema from a fresh one under the same version number.
$(printf '%s\n' "$output" | grep -v ': OK$' | sed 's/^/     /')"
        return
    fi

    local unrecorded
    unrecorded=$(cd "$MIGRATIONS_DIR" &&
        comm -23 <(ls -1 ./*.sql 2>/dev/null | sed 's|^\./||' | sort) \
            <(awk '!/^#/ && NF == 2 { print $2 }' CHECKSUMS.txt | sort))
    if [[ -n $unrecorded ]]; then
        fail PC1 "migration file(s) with no checksum entry, so a later in-place edit would be
     invisible: $(printf '%s' "$unrecorded" | tr '\n' ' ')
     Record them: cd application/backend/migrations && sha256sum \$(ls *.sql | sort -t_ -k1 -n)"
        return
    fi

    note PC1 "$recorded migration checksums frozen and matching" "$entered"
}

# ---------------------------------------------------------------------------
# PC2 — production images are hardened
# ---------------------------------------------------------------------------
dockerfile_stage() {
    awk -v want="$1" '
        toupper($1) == "FROM" { inside = (toupper($(NF-1)) == "AS" && $NF == want) }
        inside { print }
    ' "$DOCKERFILE"
}

check_image_hardening() {
    local entered=$FAILURES
    require_file PC2 "$DOCKERFILE" || return

    local stage block user
    for stage in api-runtime admin-runtime; do
        block=$(dockerfile_stage "$stage")
        if [[ -z $block ]]; then
            fail PC2 "the Dockerfile declares no '$stage' stage"
            continue
        fi

        user=$(printf '%s\n' "$block" | awk 'toupper($1) == "USER" { print $2 }' | tail -n 1)
        if [[ -z $user ]]; then
            fail PC2 "stage '$stage' never switches away from root; a container escape starts as uid 0"
        elif [[ $user == root || $user == 0 || $user == 0:* ]]; then
            fail PC2 "stage '$stage' runs as '$user'"
        fi

        if ! printf '%s\n' "$block" | grep -qE '^[[:space:]]*HEALTHCHECK'; then
            fail PC2 "stage '$stage' declares no HEALTHCHECK, so a deployment that forgets to
     define a probe reports a wedged container as running"
        fi
    done

    note PC2 "api-runtime and admin-runtime are non-root with health checks" "$entered"
}

# ---------------------------------------------------------------------------
# PC3 — demo credentials stay inside the testnet fence
# ---------------------------------------------------------------------------
check_credential_containment() {
    local entered=$FAILURES
    local -a surfaces=()
    local candidate
    for candidate in "$PROD_DIR" "$DOCKERFILE" "$ROOT/scripts" "$ROOT/.github" "$ROOT/docs/runbooks"; do
        [[ -e $candidate ]] && surfaces+=("$candidate")
    done

    local -a patterns=()
    local literal
    for literal in "${BANNED_LITERALS[@]}"; do patterns+=(-e "$literal"); done

    local hits
    # This script is excluded because it is where the banned list itself lives.
    hits=$(grep -RIn --exclude="$(basename "$SELF")" -F "${patterns[@]}" "${surfaces[@]}" 2>/dev/null)
    if [[ -n $hits ]]; then
        fail PC3 "a demo/testnet credential appears on the production surface. Remove it:
$(printf '%s\n' "$hits" | sed "s|$ROOT/||" | sed 's/^/     /')"
    fi

    # In any case and spacing, across lines too: a wallet reads every such spelling as the same seed.
    local spelled
    spelled=$(grep -RIlZ --exclude="$(basename "$SELF")" '' "${surfaces[@]}" 2>/dev/null |
        xargs -0 -r awk -v phrases="$(printf '%s\n' "${PUBLIC_PHRASES[@]}")" '
            BEGIN {
                n = split(phrases, phrase, "\n")
                for (i = 1; i <= n; i++) if (length(phrase[i]) > width) width = length(phrase[i])
            }
            FNR == 1 { tail = "" }
            FILENAME in found { next }
            {
                text = tail " " tolower($0)
                gsub(/[[:space:]]+/, " ", text)
                for (i = 1; i <= n; i++) if (index(text, phrase[i])) { found[FILENAME] = 1; print FILENAME; next }
                tail = substr(text, length(text) - width + 1)
            }')
    if [[ -n $spelled ]]; then
        fail PC3 "a public test seed phrase appears on the production surface, in some case and spacing.
     Remove it: a production seed is generated fresh and offline, and reaches the api only through
     its operator-rendered env_file:
$(printf '%s\n' "$spelled" | sed "s|^$ROOT/||" | sed 's/^/     /')"
    fi

    if require_file PC3 "$LOCAL_COMPOSE"; then
        if grep -qE '^[[:space:]]*MODE:[[:space:]]*mainnet' "$LOCAL_COMPOSE"; then
            fail PC3 "the demo compose stack sets MODE: mainnet; its shipped credentials would
     become mainnet credentials"
        fi
        if ! grep -qE '^[[:space:]]*MODE:[[:space:]]*testnet' "$LOCAL_COMPOSE"; then
            fail PC3 "the demo compose stack does not pin MODE: testnet, so nothing fences the
     credentials it ships"
        fi
        if grep -qE '^[[:space:]]*MODE:[[:space:]]*\$\{' "$LOCAL_COMPOSE"; then
            fail PC3 "the demo compose stack takes MODE from the environment; a toggle must not
     be able to promote a stack with shipped credentials to mainnet"
        fi
        if ! grep -qE 'ADMINFORTH_BOOTSTRAP_PASSWORD:[[:space:]]*\$\{ADMINFORTH_BOOTSTRAP_PASSWORD:-\}[[:space:]]*$' "$LOCAL_COMPOSE"; then
            fail PC3 "the demo compose stack no longer leaves ADMINFORTH_BOOTSTRAP_PASSWORD empty;
     an unset password is what makes first boot mint and print a strong credential instead
     of shipping one"
        fi
    fi

    # An override is layered over the demo stack, so its MODE wins.
    local stack_file
    for stack_file in "$DEPLOY_DIR"/local/*.yml; do
        [[ -f $stack_file ]] || continue
        if awk '/^[[:space:]]*MODE:/ && !/^[[:space:]]*MODE:[[:space:]]*testnet[[:space:]]*$/ { found = 1 }
                END { exit !found }' "$stack_file"; then
            fail PC3 "${stack_file#"$ROOT"/} sets MODE to something other than testnet; layered over the
     demo stack it would make the test API key that stack ships (withdrawals:write through
     nile.override.yml) a mainnet credential"
        fi
    done

    if ! grep -qxE 'application/deploy/local/?' "$DOCKERIGNORE" 2>/dev/null; then
        fail PC3 "the image build context does not exclude application/deploy/local, so a COPY could carry
     the demo stack's compose files, its test API key and its gitignored .env into a production
     image; list application/deploy/local in ${DOCKERIGNORE#"$ROOT"/}"
    fi


    note PC3 "demo credentials are confined to the testnet-fenced stack" "$entered"
}

# ---------------------------------------------------------------------------
# PC4 — secrets are interfaces
# ---------------------------------------------------------------------------
check_secret_interfaces() {
    local entered=$FAILURES
    require_file PC4 "$PROD_COMPOSE" || return
    require_file PC4 "$PROD_ENV" || return
    require_file PC4 "$FIXTURE_ENV" || return

    local body defaulted
    body=$(compose_body)
    defaulted=$(grep -nE '\$\{[A-Za-z_][A-Za-z0-9_]*:-' <<<"$body")
    if [[ -n $defaulted ]]; then
        fail PC4 "the production composition carries an inline default; a default is how a test
     value reaches production:
$(printf '%s\n' "$defaulted" | cut -d: -f1 | sed 's/^/     line /')"
    fi

    local literal_secret
    # No prefix is required before the secret-shaped name: a bare `DATABASE_URL:`
    # is exactly the key this must catch; `- KEY=value` and a quoted key also assign.
    literal_secret=$(grep -nE "^[[:space:]]*(-[[:space:]]+)?[\"']?[A-Za-z0-9_]*$SECRET_KEY_NAME_RE[\"']?[[:space:]]*[:=][[:space:]]*[^\$[:space:]]" <<<"$body")
    if [[ -n $literal_secret ]]; then
        fail PC4 "the production composition assigns a secret-shaped key a literal value. Supply it
     through the operator-rendered env_file instead:
$(printf '%s\n' "$literal_secret" | cut -d: -f1 | sed 's/^/     line /')"
    fi

    # One spelling, as for ports: a literal path lets a file in this repository supply secrets.
    local env_files
    env_files=$(awk -v quotes="\"'" '
        function check(entry) {
            if (index(quotes, substr(entry, 1, 1)) > 0) entry = substr(entry, 2, length(entry) - 2)
            if (entry !~ /^\$\{[A-Za-z_][A-Za-z0-9_]*:\?[^}]*\}$/) printf "%d: %s\n", NR, $0
        }
        /^[[:space:]]*env_file:/ {
            value = $0
            sub(/^[[:space:]]*env_file:[[:space:]]*/, "", value)
            sub(/[[:space:]]+$/, "", value)
            if (value != "") check(value); else infiles = 1
            next
        }
        infiles && /^[[:space:]]*-/ {
            entry = $0
            sub(/^[[:space:]]*-[[:space:]]*/, "", entry)
            sub(/[[:space:]]+$/, "", entry)
            check(entry)
            next
        }
        infiles && NF > 0 { infiles = 0 }
    ' <<<"$body")
    if [[ -n $env_files ]]; then
        fail PC4 "the production composition reads an env_file that is not a required input. Name the
     operator-rendered file as \`- \${VAR:?message}\`, declared in the reference's section A:
$(printf '%s\n' "$env_files" | sed 's/^/     /')"
    fi

    # On disk, tracked or not: a rendered secret file inside the checkout is one commit from the repository.
    local stray
    stray=$(find "$PROD_DIR" -mindepth 1 ! -path "$PROD_COMPOSE" ! -path "$FIXTURE_ENV" ! -path "$PROD_ENV" |
        sed "s|^$ROOT/||" | sort)
    if [[ -n $stray ]]; then
        fail PC4 "the production directory holds something besides compose.yml, fixture.env and
     production.env.reference. Settings and secrets are rendered by the operator's secret manager
     outside this repository (FIATLESS_API_ENV_FILE, FIATLESS_ADMIN_ENV_FILE); delete or move:
$(printf '%s\n' "$stray" | sed 's/^/     /')"
    fi

    # Any instruction, ONBUILD and heredocs included: ENV and ARG persist in the image or its history, and a
    # RUN writes into a layer. Continuations join as Docker joins them.
    local baked_secret
    if [[ -f $DOCKERFILE ]]; then
        baked_secret=$(awk -v secret="[^A-Za-z0-9_][A-Za-z0-9_]*$SECRET_KEY_NAME_RE[^A-Za-z0-9_]" '
            /^[[:space:]]*#/ { next }
            {
                if (pending == "") start = NR
                line = pending $0
                pending = ""
            }
            line ~ /\\[[:space:]]*$/ { sub(/\\[[:space:]]*$/, "", line); pending = line; next }
            (" " line " ") ~ secret { print "line " start }
        ' "$DOCKERFILE")
    fi
    if [[ -n $baked_secret ]]; then
        fail PC4 "the Dockerfile names a secret-shaped variable outside a comment, so the image or its build
     history carries it to everyone who pulls it. Remove it; each service reads its secrets at run
     time from its operator-rendered env_file:
$(printf '%s\n' "$baked_secret" | sed 's/^/     /')"
    fi
    # A different escape character would hide a continuation from the join above.
    if [[ -f $DOCKERFILE ]] && grep -qiE '^[[:space:]]*#[[:space:]]*escape[[:space:]]*=' "$DOCKERFILE"; then
        fail PC4 "the Dockerfile sets an escape parser directive. Remove it: this contract reads the
     Dockerfile with the default backslash escape"
    fi

    # Mainnet startup refuses to run without these, so the interface must ask for them.
    local required
    for required in API_AUTH_KEYS_JSON WEBHOOK_SIGNING_KEY; do
        if ! grep -qE "^$required=" "$PROD_ENV"; then
            fail PC4 "the operator interface (${PROD_ENV#"$ROOT"/}) does not declare $required, which a
     mainnet process refuses to start without"
        fi
    done

    local line key value
    while IFS= read -r line; do
        [[ $line =~ ^[A-Za-z_][A-Za-z0-9_]*= ]] || continue
        key=${line%%=*}
        value=$(env_value "$line")
        if [[ $key =~ $SECRET_KEY_RE && -n $value ]]; then
            fail PC4 "$key carries a value in the production reference. Every secret is empty
     there: a secret with a value in the repository is a secret that ships."
        fi
    done <"$PROD_ENV"

    while IFS= read -r line; do
        [[ $line =~ ^[A-Za-z_][A-Za-z0-9_]*= ]] || continue
        key=${line%%=*}
        value=$(env_value "$line")
        [[ -z $value ]] && continue
        if [[ $key =~ $SECRET_KEY_RE || $key =~ $URL_KEY_RE || $key =~ _IMAGE$ ]]; then
            if [[ $value != *fixture* ]]; then
                fail PC4 "$key in fixture.env is not recognisably a fixture. Every credential,
     endpoint and image reference in that file must contain 'fixture' so it cannot be
     mistaken for, or quietly replaced by, something real."
            fi
        fi
    done <"$FIXTURE_ENV"

    note PC4 "secrets are supplied through env/file interfaces with no repository-side values" "$entered"
}

# ---------------------------------------------------------------------------
# PC5 — mainnet transport admission
# ---------------------------------------------------------------------------
check_transport_admission() {
    local entered=$FAILURES
    require_file PC5 "$PROD_ENV" || return
    require_file PC5 "$PROD_COMPOSE" || return

    local line key value
    local -A seen=()
    while IFS= read -r line; do
        [[ $line =~ ^[A-Za-z_][A-Za-z0-9_]*= ]] || continue
        key=${line%%=*}
        value=$(env_value "$line")
        seen[$key]=$value

        if [[ $key == MODE && $value != mainnet ]]; then
            fail PC5 "the production reference sets MODE=$value; it describes a mainnet deployment"
        fi
        if [[ $key == DATABASE_SSLMODE && $value != verify-full ]]; then
            fail PC5 "DATABASE_SSLMODE=$value; mainnet startup requires verify-full and will refuse
     anything weaker"
        fi
        if [[ $key =~ $URL_KEY_RE && -n $value ]]; then
            if [[ $value != https://* && $value != wss://* && $line != *"$PRIVATE_TRANSPORT_MARKER"* ]]; then
                fail PC5 "$key is not admitted: '$value'. Endpoints must be https:// or wss://, or
     the line must declare '$PRIVATE_TRANSPORT_MARKER' to state that the hop never leaves a
     private network."
            fi
        fi
        if [[ ($value == *http://* || $value == *ws://*) && $line != *"$PRIVATE_TRANSPORT_MARKER"* ]]; then
            fail PC5 "$key uses a plaintext scheme with no private-transport declaration: '$value'"
        fi
    done <"$PROD_ENV"

    local required_value
    for required_value in \
        'MODE=mainnet' \
        'DATABASE_SSLMODE=verify-full' \
        'TRON_NODE_TLS=true' \
        'EVM_DYNAMIC_ALLOW_PRIVATE_RPC=false' \
        'WEBHOOK_ALLOW_PRIVATE_ENDPOINTS=false'; do
        key=${required_value%%=*}
        value=${required_value#*=}
        if [[ ${seen[$key]+set} != set ]]; then
            fail PC5 "the production reference does not declare $key; $required_value is part of
     mainnet transport admission"
        elif [[ ${seen[$key]} != "$value" ]]; then
            fail PC5 "$key=${seen[$key]}, expected $required_value"
        fi
    done

    # Every entry of every `ports:` block, whatever its quoting. Matching the
    # double-quoted spelling alone would let `- 0.0.0.0:8080:8080` (valid, plain
    # YAML) and the long `- target:/published:` form publish off loopback while
    # this check reported ok. The long form is rejected too: this contract
    # accepts exactly one spelling, "127.0.0.1:<host>:<container>".
    local published
    published=$(compose_body | awk -v quotes="\"'" '
        /^[[:space:]]*ports:[[:space:]]*$/ { inports = 1; next }
        inports && /^[[:space:]]*-/ {
            entry = $0
            sub(/^[[:space:]]*-[[:space:]]*/, "", entry)
            if (index(quotes, substr(entry, 1, 1)) > 0) entry = substr(entry, 2)
            if (entry !~ /^127\.0\.0\.1:/) printf "%d: %s\n", NR, $0
            next
        }
        inports && NF > 0 { inports = 0 }
    ')
    if [[ -n $published ]]; then
        fail PC5 "the production composition publishes a port off loopback:
$(printf '%s\n' "$published" | sed 's/^/     /')
     Binding 127.0.0.1 only is what makes 'mainnet ingress is TLS' enforceable here: the
     services are unreachable without the operator's TLS terminator in front of them."
    fi

    note PC5 "mainnet transport admission is declared for ingress, database, nodes and indexers" "$entered"
}

# ---------------------------------------------------------------------------
# PC6 — deployment, migration and rollback contract
# ---------------------------------------------------------------------------
check_deploy_contract() {
    local entered=$FAILURES
    require_file PC6 "$PROD_COMPOSE" || return
    require_file PC6 "$PROD_ENV" || return

    local body
    body=$(compose_body)

    if grep -qE '^[[:space:]]+build:' <<<"$body"; then
        fail PC6 "the production composition builds an image. Production runs the exact artifact
     that was built, scanned and verified, supplied as a digest-pinned input."
    fi

    local service
    for service in migrate migrate-down; do
        if ! grep -qE "^[[:space:]]{2}$service:" <<<"$body"; then
            fail PC6 "the production composition has no '$service' service; schema change and
     rollback are jobs, not side effects of application start"
        fi
    done

    local app
    for app in api admin; do
        if ! awk -v svc="$app" '
            $0 ~ "^  " svc ":" { inside = 1; next }
            /^  [a-z-]+:/ { inside = 0 }
            inside && /service_completed_successfully/ { found = 1 }
            END { exit(found ? 0 : 1) }
        ' "$PROD_COMPOSE"; then
            fail PC6 "service '$app' does not wait for the migration job to complete successfully;
     an application that starts against an unmigrated or half-migrated schema writes money
     state through the wrong constraints"
        fi
    done

    local unrequired
    unrequired=$(grep -oE '\$\{[A-Za-z_][A-Za-z0-9_]*[^}]*\}' <<<"$body" |
        grep -vE '^\$\{[A-Za-z_][A-Za-z0-9_]*:\?' | sort -u)
    if [[ -n $unrequired ]]; then
        fail PC6 "the production composition uses an input that is not required. Every \${VAR}
     must use the \${VAR:?message} form so a missing value fails the render instead of
     resolving to nothing:
$(printf '%s\n' "$unrequired" | cut -c3- | grep -oE '^[A-Za-z_][A-Za-z0-9_]*' | sort -u | sed 's/^/     /')"
    fi

    local declared used name
    declared=$(grep -oE '^[A-Za-z_][A-Za-z0-9_]*=' "$PROD_ENV" | tr -d '=' | sort -u)
    used=$(grep -oE '\$\{[A-Za-z_][A-Za-z0-9_]*' <<<"$body" | cut -c3- | sort -u)
    while IFS= read -r name; do
        [[ -z $name ]] && continue
        if ! printf '%s\n' "$declared" | grep -qx "$name"; then
            fail PC6 "the production composition requires $name, which the operator interface
     (${PROD_ENV#"$ROOT"/}) never declares. An input nobody documented is an input nobody
     supplies."
        fi
    done <<<"$used"

    note PC6 "migration and rollback are jobs, and every deployment input is a declared, required digest/value" "$entered"
}

# ---------------------------------------------------------------------------
# PC7 — the restore contract exists and something runs it
# ---------------------------------------------------------------------------
check_restore_contract() {
    local entered=$FAILURES
    require_file PC7 "$RESTORE_SQL" || return

    local name=restore-contract.sql
    if ! require_file PC7 "$RESTORE_FIXTURE"; then
        return
    fi
    if ! grep -q "$name" "$RESTORE_FIXTURE"; then
        fail PC7 "the restore fixture does not read ${RESTORE_SQL#"$ROOT"/}. A restore check that
     tests a copy of the query proves nothing about the one operators run."
    fi
    if [[ -f $RESTORE_RUNBOOK ]]; then
        if ! grep -q "$name" "$RESTORE_RUNBOOK"; then
            fail PC7 "the backup/restore runbook never names ${name}, so an operator has no
     instruction that reaches it"
        fi
    else
        fail PC7 "missing required file ${RESTORE_RUNBOOK#"$ROOT"/}"
    fi

    note PC7 "the restore evidence contract exists and is reachable from both the fixture and the runbook" "$entered"
}

# ---------------------------------------------------------------------------
# PC8 — the rollback job renders an argv golang-migrate can parse
# ---------------------------------------------------------------------------
# The property that matters is the argv golang-migrate's CLI receives, and that
# argv only exists after ${...} interpolation runs. Reading the YAML text is
# not enough to see this: 'down', '-limit', '1' is a perfectly well-formed
# three-item list, and golang-migrate v4.19.1's down subcommand only rejects
# -limit once it tries to parse that argv. So this check shells out, to the
# same `docker compose ... config` an operator's own rollback command resolves
# through.
check_rollback_argv() {
    local entered=$FAILURES
    require_file PC8 "$PROD_COMPOSE" || return
    require_file PC8 "$FIXTURE_ENV" || return

    local rendered status
    rendered=$(docker compose --env-file "$FIXTURE_ENV" --profile rollback -f "$PROD_COMPOSE" config --format json 2>&1)
    status=$?
    if [[ $status -ne 0 ]]; then
        fail PC8 "rendering the rollback profile failed, so the operator's 'docker compose --profile
     rollback run --rm migrate-down' would fail before golang-migrate ever runs:
$(printf '%s\n' "$rendered" | sed 's/^/     /')"
        return
    fi

    local command_json jq_status
    command_json=$(printf '%s' "$rendered" | jq -ce '.services["migrate-down"].command // empty' 2>&1)
    jq_status=$?
    if [[ $jq_status -ne 0 || -z $command_json ]]; then
        fail PC8 "the rendered composition has no migrate-down command array to check"
        return
    fi

    local count path_arg db_arg down_arg step_arg
    count=$(printf '%s' "$command_json" | jq 'length')
    path_arg=$(printf '%s' "$command_json" | jq -r '.[0] // empty')
    db_arg=$(printf '%s' "$command_json" | jq -r '.[1] // empty')
    down_arg=$(printf '%s' "$command_json" | jq -r '.[2] // empty')
    step_arg=$(printf '%s' "$command_json" | jq -r '.[3] // empty')

    if [[ $count -ne 4 ]]; then
        fail PC8 "migrate-down's rendered command is $command_json ($count element(s)). golang-migrate
     v4.19.1's down subcommand takes exactly [-path=..., -database=..., down, <count>] -- a
     positional count or -all, never a -limit flag"
    elif [[ $path_arg != -path=/migrations ]]; then
        fail PC8 "migrate-down's first argument is '$path_arg', not -path=/migrations"
    elif [[ $db_arg != -database=* ]]; then
        fail PC8 "migrate-down's second argument is '$db_arg', not a -database=<dsn>"
    elif [[ $down_arg != down ]]; then
        fail PC8 "migrate-down's third argument is '$down_arg', not the literal down subcommand"
    elif ! [[ $step_arg =~ ^[1-9][0-9]*$ ]]; then
        fail PC8 "migrate-down's fourth argument is '$step_arg', not a positive integer step count"
    fi

    note PC8 "the rendered rollback argv is exactly [-path=..., -database=..., down, <positive integer>]" "$entered"
}

# ---------------------------------------------------------------------------
# PC9 — the composition as docker compose reads it carries no value
# ---------------------------------------------------------------------------
# YAML spells an entry in shapes PC4's line checks never see: a value on the next line, a flow map or
# sequence, an explicit key, a merged anchor. The rendered model has one shape for all of them. Every
# profile is on, paths stay as written, and no value is printed.
check_rendered_secrets() {
    local entered=$FAILURES
    require_file PC9 "$PROD_COMPOSE" || return

    local rendered found
    if ! rendered=$(docker compose -f "$PROD_COMPOSE" --profile '*' config --no-interpolate \
        --no-path-resolution --format json 2>/dev/null); then
        fail PC9 "docker compose cannot render ${PROD_COMPOSE#"$ROOT"/}, so the values it passes cannot
     be checked. See why: docker compose -f compose.yml --profile '*' config --no-interpolate"
        return
    fi
    if ! found=$(printf '%s' "$rendered" | jq -r --arg names "$SECRET_KEY_NAME_RE" '
        def required: type == "string" and test("^\\$\\{[A-Za-z_][A-Za-z0-9_]*:\\?[^}]*\\}$");
        def named: if test("^[A-Za-z_][A-Za-z0-9_]*$") then . else "(a key that is not a variable name)" end;
        (.services // {} | to_entries[] | .key as $service | .value as $spec |
            (($spec.environment // {}) |
                if type == "array" then .[] | tostring | split("=") |
                    {key: .[0], value: (if length > 1 then .[1:] | join("=") else null end)}
                else to_entries[] end |
                select(.value | required | not) | "services.\($service).environment.\(.key | named)"),
            (($spec.env_file // []) | if type == "array" then .[] else . end |
                if type == "object" then .path else . end |
                select(required | not) | "services.\($service).env_file"),
            (("entrypoint", "command") as $field | ($spec[$field] // []) | if type == "array" then .[] else . end |
                tostring | gsub("\\$\\{[A-Za-z_][A-Za-z0-9_]*:\\?[^}]*\\}"; "") |
                select(" \(.) " | test("[^A-Za-z0-9_][A-Za-z0-9_]*" + $names + "[^A-Za-z0-9_]")) |
                "services.\($service).\($field)")),
        (("configs", "secrets") as $top | (.[$top] // {}) | to_entries[] |
            select(.value.content != null) | "\($top).\(.key)")'); then
        fail PC9 "the rendered composition is not the JSON this check reads"
        return
    fi
    if [[ -n $found ]]; then
        fail PC9 "the production composition passes a value where only a required input belongs. Every
     environment value and env_file path is exactly one \${VAR:?message}, no entrypoint or command
     names a secret-shaped variable, and no config or secret carries inline content. Supply the value
     through the operator-rendered env_file instead:
$(printf '%s\n' "$found" | sed 's/^/     /')"
    fi

    note PC9 "every service takes its values through required inputs, as docker compose renders them" "$entered"
}

run_checks() {
    check_migration_manifest
    check_image_hardening
    check_credential_containment
    check_secret_interfaces
    check_transport_admission
    check_deploy_contract
    check_restore_contract
    check_rollback_argv
    check_rendered_secrets

    if [[ $FAILURES -gt 0 ]]; then
        printf '\n%d production contract check(s) failed.\n' "$FAILURES" >&2
        return 1
    fi
    printf '\nProduction contract intact. This says the contract holds, not that anything is deployed:\n'
    printf 'credentials, cloud topology, image signing, restore drills and human approval remain human-owned mainnet release gates.\n'
    return 0
}

# ---------------------------------------------------------------------------
# Self-test: break one property at a time and require the owning check to fire
# ---------------------------------------------------------------------------
populate_sandbox() {
    local sandbox=$1 path
    for path in application/deploy application/backend/migrations \
        application/backend/internal/release scripts .github docs/runbooks; do
        [[ -e $ROOT/$path ]] || continue
        mkdir -p "$sandbox/$(dirname "$path")"
        cp -a "$ROOT/$path" "$sandbox/$path"
    done
}

self_test() {
    local sandbox output status expected description mutation
    local cases=0 bad=0

    sandbox=$(mktemp -d)
    populate_sandbox "$sandbox"
    if ! output=$(FIATLESS_CONTRACT_ROOT=$sandbox "$SELF" 2>&1); then
        printf 'SELF-TEST ABORT: the unmutated sandbox does not pass, so no mutation below would prove anything.\n%s\n' "$output" >&2
        rm -rf "$sandbox"
        return 1
    fi
    rm -rf "$sandbox"
    printf 'ok   sandbox  an unmutated copy of the contract passes\n'

    # expected-check | description | mutation applied inside the sandbox
    local -a mutations=(
        # The file must EXIST for this to test what it claims. `>>` creates a missing
        # file rather than failing, so a stale name here would silently turn this
        # into a second copy of the "no manifest entry" case below and stop testing
        # in-place edits altogether. G0 renamed the stream; this is the new v1.
        "PC1|an applied migration is edited in place|test -f application/backend/migrations/1_networks_assets_projects_wallets.up.sql && printf '\n-- edited\n' >> application/backend/migrations/1_networks_assets_projects_wallets.up.sql"
        "PC1|a new migration ships with no manifest entry|printf 'SELECT 1;\n' > application/backend/migrations/999_unrecorded.up.sql"
        "PC2|the api image goes back to running as root|sed -i 's/^USER fiatless$/USER root/' application/deploy/Dockerfile"
        "PC2|the admin image loses its health check|sed -i '/^HEALTHCHECK.*$/,+1d' application/deploy/Dockerfile"
        "PC3|a demo secret is pasted into the production composition|sed -i 's|name: fiatless|name: local-development-secret-change-me|' application/deploy/production/compose.yml"
        "PC3|the demo stack is switched to mainnet|sed -i 's/MODE: testnet/MODE: mainnet/' application/deploy/local/compose.yml"
        "PC3|the demo stack ships a first-boot admin password again|sed -i 's|ADMINFORTH_BOOTSTRAP_PASSWORD: \${ADMINFORTH_BOOTSTRAP_PASSWORD:-}|ADMINFORTH_BOOTSTRAP_PASSWORD: hunter2|' application/deploy/local/compose.yml"
        "PC3|the local test API key reaches the production reference|grep -q '^API_AUTH_KEYS_JSON=\$' application/deploy/production/production.env.reference && sed -i 's|^API_AUTH_KEYS_JSON=\$|API_AUTH_KEYS_JSON=207628eb5920c122474d94eb01e4edecd3927832b14b2084ee0c19645516237d|' application/deploy/production/production.env.reference"
        "PC3|an override promotes the demo stack to mainnet|grep -q '^    environment:\$' application/deploy/local/nile.override.yml && sed -i '0,/^    environment:\$/s//    environment:\n      MODE: mainnet/' application/deploy/local/nile.override.yml"
        "PC3|the image build context stops excluding the demo stack|grep -qx 'application/deploy/local' application/deploy/Dockerfile.dockerignore && sed -i '/^application\/deploy\/local\$/d' application/deploy/Dockerfile.dockerignore"
        "PC3|a public test seed phrase reaches a production artifact|test -f application/deploy/Dockerfile && printf '# test test test test test test test test test test test junk\n' >> application/deploy/Dockerfile"
        "PC3|a public test seed phrase is spelled with a double space|test -f docs/runbooks/production-deploy-and-rollback.md && printf 'ETHEREUM_WALLET_MNEMONIC=test  test test test test test test test test test test junk\n' >> docs/runbooks/production-deploy-and-rollback.md"
        "PC3|a public test seed phrase is written one word per line|test -f docs/runbooks/production-deploy-and-rollback.md && printf '%s\n' test test test test test test test test test test test junk >> docs/runbooks/production-deploy-and-rollback.md"
        "PC3|a public test seed phrase is in capitals|test -f application/deploy/production/production.env.reference && printf '# TEST TEST TEST TEST TEST TEST TEST TEST TEST TEST TEST JUNK\n' >> application/deploy/production/production.env.reference"
        "PC4|a secret gains a value in the operator interface|sed -i 's/^ADMINFORTH_SECRET=$/ADMINFORTH_SECRET=hunter2/' application/deploy/production/production.env.reference"
        "PC4|the composition grows an inline default|sed -i 's|\${FIATLESS_API_PORT:?[^}]*}|\${FIATLESS_API_PORT:-hunter2}|' application/deploy/production/compose.yml"
        "PC4|a credential is hardcoded into the production composition|sed -i 's|^    restart: unless-stopped\$|    environment:\n      ADMINFORTH_SECRET: hunter2\n      DATABASE_URL: postgres://u:p@prod-db/fiatless\n    restart: unless-stopped|' application/deploy/production/compose.yml"
        "PC4|the operator interface stops asking for the webhook signing key|grep -q '^WEBHOOK_SIGNING_KEY=\$' application/deploy/production/production.env.reference && sed -i '/^WEBHOOK_SIGNING_KEY=\$/d' application/deploy/production/production.env.reference"
        "PC4|a fixture image reference is replaced by a real-looking one|sed -i 's|^FIATLESS_API_IMAGE=.*|FIATLESS_API_IMAGE=ghcr.io/acme/api@sha256:0000000000000000000000000000000000000000000000000000000000000000|' application/deploy/production/fixture.env"
        "PC4|a secret is a literal compose list item|sed -i '0,/^    restart: unless-stopped\$/s//    environment:\n      - ETHEREUM_WALLET_MNEMONIC=hunter2\n    restart: unless-stopped/' application/deploy/production/compose.yml"
        "PC4|a secret is a quoted literal compose list item|sed -i '0,/^    restart: unless-stopped\$/s//    environment:\n      - \"TRON_WALLET_MNEMONIC=hunter2\"\n    restart: unless-stopped/' application/deploy/production/compose.yml"
        "PC4|a secret is a literal under a quoted compose key|sed -i 's|^      CONSOLE_CSP_REPORT_ONLY:|      \"BSC_WALLET_MNEMONIC\": hunter2\n&|' application/deploy/production/compose.yml"
        "PC4|the api image bakes a secret into an ENV|sed -i 's/^USER fiatless\$/ENV ETHEREUM_WALLET_MNEMONIC=hunter2\n&/' application/deploy/Dockerfile"
        "PC4|a builder stage takes a secret as an ARG|sed -i 's/^ENV CI=true\$/ARG TRON_WALLET_PASSPHRASE\n&/' application/deploy/Dockerfile"
        "PC4|a secret hides on an ENV continuation line|sed -i 's/^ENV NODE_ENV=production\$/& \\\\\n    BSC_WALLET_MNEMONIC=hunter2/' application/deploy/Dockerfile"
        "PC4|a secret's name is split across a continuation|grep -q '^ENV NODE_ENV=production\$' application/deploy/Dockerfile && sed -i 's/^ENV NODE_ENV=production\$/& \\\\\n    BSC_WALLET_MNEM\\\\\nONIC=hunter2/' application/deploy/Dockerfile"
        "PC4|a lower-case env instruction bakes a secret|grep -q '^USER fiatless\$' application/deploy/Dockerfile && sed -i 's/^USER fiatless\$/env ETHEREUM_WALLET_MNEMONIC=hunter2\n&/' application/deploy/Dockerfile"
        "PC4|an ONBUILD trigger bakes a secret|grep -q '^USER fiatless\$' application/deploy/Dockerfile && sed -i 's/^USER fiatless\$/ONBUILD ENV ETHEREUM_WALLET_MNEMONIC=hunter2\n&/' application/deploy/Dockerfile"
        "PC4|a RUN writes a secret into a file in the image|grep -q '^USER fiatless\$' application/deploy/Dockerfile && sed -i 's|^USER fiatless\$|RUN printf \"ETHEREUM_WALLET_MNEMONIC=hunter2\" > /app/seed.env\n&|' application/deploy/Dockerfile"
        "PC4|the Dockerfile changes its escape character|grep -q '^# syntax=' application/deploy/Dockerfile && sed -i 's|^# syntax=.*|&\n# escape=\`|' application/deploy/Dockerfile"
        "PC4|the api reads a literal env_file path in the repository|printf 'PORT=8080\n' > application/deploy/api.settings && sed -i 's|^      - \${FIATLESS_API_ENV_FILE:?[^}]*}\$|      - ../api.settings|' application/deploy/production/compose.yml && grep -q '^      - ../api.settings\$' application/deploy/production/compose.yml"
        "PC4|the api reads a scalar env_file path|printf 'PORT=8080\n' > application/deploy/api.settings && sed -i -z 's|    env_file:\n      - \${FIATLESS_API_ENV_FILE:?[^}]*}\n|    env_file: ../api.settings\n|' application/deploy/production/compose.yml && grep -q '^    env_file: ../api.settings\$' application/deploy/production/compose.yml"
        "PC4|the api reads a quoted env_file path|printf 'PORT=8080\n' > application/deploy/api.settings && sed -i 's|^      - \${FIATLESS_API_ENV_FILE:?[^}]*}\$|      - \"../api.settings\"|' application/deploy/production/compose.yml && grep -q '^      - \"../api.settings\"\$' application/deploy/production/compose.yml"
        "PC4|an env file is added to the production directory|printf 'ETHEREUM_WALLET_MNEMONIC=hunter2\n' > application/deploy/production/seeds.env"
        "PC4|a secrets file with no env suffix is added to the production directory|printf 'ETHEREUM_WALLET_MNEMONIC=hunter2\n' > application/deploy/production/api-secrets"
        "PC5|a node endpoint drops to plaintext|sed -i 's|^ETHEREUM_NODE_URL=https://|ETHEREUM_NODE_URL=http://|' application/deploy/production/production.env.reference"
        "PC5|the database TLS mode is weakened|sed -i 's/^DATABASE_SSLMODE=verify-full/DATABASE_SSLMODE=require/' application/deploy/production/production.env.reference"
        "PC5|Tron falls back to plaintext gRPC|sed -i 's/^TRON_NODE_TLS=true/TRON_NODE_TLS=false/' application/deploy/production/production.env.reference"
        "PC5|the api port is published off loopback|sed -i 's|\"127.0.0.1:\${FIATLESS_API_PORT|\"0.0.0.0:\${FIATLESS_API_PORT|' application/deploy/production/compose.yml"
        "PC5|the api port is published off loopback without quotes|sed -i 's|- \"127.0.0.1:|- 0.0.0.0:|' application/deploy/production/compose.yml"
        "PC6|the api stops waiting for the migration job|sed -i '0,/service_completed_successfully/s//service_started/' application/deploy/production/compose.yml"
        "PC6|the composition requires an undocumented input|sed -i 's|restart: unless-stopped|user: \${FIATLESS_UNDOCUMENTED:?nope}|' application/deploy/production/compose.yml"
        "PC7|the restore contract query is deleted|rm -f application/deploy/restore/restore-contract.sql"
        "PC8|the rollback command keeps -limit|sed -i '/^      - down\$/a\      - -limit' application/deploy/production/compose.yml"
        "PC8|the rollback step count is missing|sed -i '/\${FIATLESS_ROLLBACK_STEPS:?[^}]*}/d' application/deploy/production/compose.yml"
        "PC8|the rollback step count is zero|sed -i 's|^FIATLESS_ROLLBACK_STEPS=.*|FIATLESS_ROLLBACK_STEPS=0|' application/deploy/production/fixture.env"
        "PC8|the rollback step count is negative|sed -i 's|^FIATLESS_ROLLBACK_STEPS=.*|FIATLESS_ROLLBACK_STEPS=-3|' application/deploy/production/fixture.env"
        "PC8|the rollback step count is not an integer|sed -i 's|^FIATLESS_ROLLBACK_STEPS=.*|FIATLESS_ROLLBACK_STEPS=abc|' application/deploy/production/fixture.env"
        "PC9|a secret's value sits on the line after its key|grep -q '^      CONSOLE_CSP_REPORT_ONLY:' application/deploy/production/compose.yml && sed -i 's|^      CONSOLE_CSP_REPORT_ONLY:|      ETHEREUM_WALLET_MNEMONIC:\n        hunter2 words\n&|' application/deploy/production/compose.yml"
        "PC9|a secret is a flow mapping|grep -q '^    ports:\$' application/deploy/production/compose.yml && sed -i '0,/^    ports:\$/s||    environment: { BSC_WALLET_MNEMONIC: hunter2 }\n&|' application/deploy/production/compose.yml"
        "PC9|a secret is a flow sequence|grep -q '^    ports:\$' application/deploy/production/compose.yml && sed -i '0,/^    ports:\$/s||    environment: [ \"ETHEREUM_WALLET_MNEMONIC=hunter2\" ]\n&|' application/deploy/production/compose.yml"
        "PC9|an environment entry carries a value as its name|grep -q '^    ports:\$' application/deploy/production/compose.yml && sed -i '0,/^    ports:\$/s||    environment: [ \"hunter2 words\" ]\n&|' application/deploy/production/compose.yml"
        "PC9|a secret hides behind an explicit key|grep -q '^      CONSOLE_CSP_REPORT_ONLY:' application/deploy/production/compose.yml && sed -i 's|^      CONSOLE_CSP_REPORT_ONLY:|      ? ETHEREUM_WALLET_MNEMONIC\n      : hunter2\n&|' application/deploy/production/compose.yml"
        "PC9|a secret is merged in from an anchor|grep -q '^name: fiatless\$' application/deploy/production/compose.yml && grep -q '^      CONSOLE_CSP_REPORT_ONLY:' application/deploy/production/compose.yml && sed -i -e 's|^name: fiatless\$|&\nx-env: \&env { ETHEREUM_WALLET_MNEMONIC: hunter2 }|' -e 's|^      CONSOLE_CSP_REPORT_ONLY:|      <<: *env\n&|' application/deploy/production/compose.yml"
        "PC9|the api's entrypoint sets a secret|grep -q '^    ports:\$' application/deploy/production/compose.yml && sed -i '0,/^    ports:\$/s||    entrypoint: [\"/bin/sh\", \"-c\", \"ETHEREUM_WALLET_MNEMONIC=hunter2 exec /app/fiatless\"]\n&|' application/deploy/production/compose.yml"
        "PC9|an env_file path is merged in from an anchor|printf 'PORT=8080\n' > application/deploy/api.settings && grep -q '^name: fiatless\$' application/deploy/production/compose.yml && grep -q '^  migrate:\$' application/deploy/production/compose.yml && sed -i -e 's|^name: fiatless\$|&\nx-files: \&files { env_file: ../api.settings }|' -e 's|^  migrate:\$|&\n    <<: *files|' application/deploy/production/compose.yml"
        "PC9|a config carries inline content|test -f application/deploy/production/compose.yml && printf 'configs:\n  seed:\n    content: hunter2\n' >> application/deploy/production/compose.yml"
    )

    local entry
    for entry in "${mutations[@]}"; do
        expected=${entry%%|*}
        description=${entry#*|}
        mutation=${description#*|}
        description=${description%%|*}
        cases=$((cases + 1))

        sandbox=$(mktemp -d)
        populate_sandbox "$sandbox"
        if ! (cd "$sandbox" && eval "$mutation") >/dev/null 2>&1; then
            printf 'SELF-TEST FAIL: could not apply mutation "%s"\n' "$description" >&2
            bad=$((bad + 1))
            rm -rf "$sandbox"
            continue
        fi

        output=$(FIATLESS_CONTRACT_ROOT=$sandbox "$SELF" 2>&1)
        status=$?
        rm -rf "$sandbox"

        if [[ $status -eq 0 ]]; then
            printf 'SELF-TEST FAIL: %s -> the verifier still passed\n' "$description" >&2
            bad=$((bad + 1))
        elif ! printf '%s' "$output" | grep -q "FAIL $expected "; then
            printf 'SELF-TEST FAIL: %s -> failed, but not with %s:\n%s\n' "$description" "$expected" "$output" >&2
            bad=$((bad + 1))
        elif [[ $output == *hunter2* ]]; then
            # hunter2 stands in for a real secret wherever a case plants one; a check names where it is, never it.
            printf 'SELF-TEST FAIL: %s -> the failure prints the planted value\n' "$description" >&2
            bad=$((bad + 1))
        else
            printf 'ok   %s  fails when %s\n' "$expected" "$description"
        fi
    done

    if [[ $bad -gt 0 ]]; then
        printf '\n%d of %d self-test mutations did not produce the expected failure.\n' "$bad" "$cases" >&2
        return 1
    fi
    printf '\nAll %d mutations produced the expected failure: every check above can fail.\n' "$cases"
    return 0
}

case "${1:-}" in
"") run_checks ;;
--self-test) self_test ;;
*)
    printf 'usage: %s [--self-test]\n' "$(basename "$SELF")" >&2
    exit 2
    ;;
esac
