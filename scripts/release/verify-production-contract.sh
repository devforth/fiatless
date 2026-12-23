#!/usr/bin/env bash
#
# verify-production-contract.sh — check the repository-owned half of the
# production contract.
#
# WHAT IT CHECKS, AND WHY EACH ONE IS HERE
#
#   PC1  the migration set is checksum-frozen and the manifest matches disk
#   PC2  the production images run non-root and declare their own health check, and the composition runs them
#        read-only with every capability dropped and no new privileges
#   PC3  no test or default credential, and no seed phrase, can reach a production-mode artifact, and no seed but a
#        public test phrase is in a file or a commit that goes public
#   PC4  every externally supplied secret is an interface, never a value, and none mainnet needs is missing
#   PC5  transport admission is declared for ingress and every provider
#   PC6  migration is a job, and images arrive as digest inputs
#   PC7  retired with the backup tooling: Fiatless ships none (application/frontend/docs-site/operate/run/backups-and-recovery.md)
#   PC8  retired with the rollback job: a release rolls back by its images, and the schema only moves forward
#   PC9  the rendered composition passes every value through a required input, sets no other field, and runs the api
#        as PID 1
#   PC10 no documented command prints the whole compose render, or starts a "clean" shell that reads the profile
#   PC11 the images build from base images pinned by digest, CI's scanner and tool images are pinned by digest, and the
#        console's bundle takes no npm version published in the last few days
#   PC12 the seed library is the reviewed go-bip39 v1.1.0, by its recorded hash
#   PC13 the role bootstrap turns JIT off on the console's role, which no pooler can drop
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
ADMIN_START=$DEPLOY_DIR/admin-start.sh
STATIC_DIR=$ROOT/application/backend/static
PROD_DIR=$DEPLOY_DIR/production
PROD_COMPOSE=$PROD_DIR/compose.yml
PROD_ENV=$PROD_DIR/production.env.reference
FIXTURE_ENV=$PROD_DIR/fixture.env
LOCAL_COMPOSE=$DEPLOY_DIR/local/compose.yml
MIGRATIONS_DIR=$ROOT/application/backend/migrations
MANIFEST=$MIGRATIONS_DIR/CHECKSUMS.txt
# The operator pages: operators copy commands and settings from them.
DOCS_SITE=$ROOT/application/frontend/docs-site
# Its installed dependencies and build output are no file of this repository, so no check reads them.
DOCS_SITE_UNTRACKED=(-path "$DOCS_SITE/node_modules" -o -path "$DOCS_SITE/.vitepress/dist"
    -o -path "$DOCS_SITE/.vitepress/cache" -o -path "$DOCS_SITE/.vitepress/.temp")
ROLE_BOOTSTRAP=$DEPLOY_DIR/bootstrap-db-roles.sh
GO_MOD=$ROOT/application/backend/go.mod
GO_SUM=$ROOT/application/backend/go.sum
CI_WORKFLOWS=$ROOT/.github/workflows

# The seed library's reviewed release (its upstream repository is gone), as go.sum and sum.golang.org record it.
SEED_LIBRARY='github.com/tyler-smith/go-bip39'
SEED_LIBRARY_SUM="$SEED_LIBRARY v1.1.0 h1:5eUemwrMargf3BSLRRCalXT93Ns6pQJIjYQN2nyfOP8=
$SEED_LIBRARY v1.1.0/go.mod h1:gUYDtqQw1JS3ZJ8UWVcGTGqqr6YIN3CWg+kkNaLt55U="

# A key whose NAME says it carries a secret. Used three ways: such a key must
# be empty in the reference, must never be a literal in the composition, and
# must be an obvious fixture in the fixture file.
SECRET_KEY_RE='(PASSWORD|PASSPHRASE|SECRET|MNEMONIC|API_KEY|KEYS_JSON|HMAC_KEY|SIGNING_KEY|TOKEN|DATABASE_URL|DSN)$'
# The same names with no anchor. Interpolating SECRET_KEY_RE into the MIDDLE of
# a larger grep -E pattern puts its `$` before a `)`, where GNU grep reads it as
# an end-of-line anchor -- so the surrounding pattern demands characters after
# end of line and can never match. Use this variant inside a bigger expression,
# SECRET_KEY_RE only for whole-key `[[ =~ ]]` tests.
SECRET_KEY_NAME_RE=${SECRET_KEY_RE%'$'}
# A key whose NAME says it carries an endpoint. Such a key declares its
# transport in the reference.
URL_KEY_RE='(NODE_URL|RPC_URL|BASE_URL)$'
# A URL that carries a password: scheme://user:password@.
URL_PASSWORD_RE='[A-Za-z][A-Za-z0-9+.-]*://[^/?#@[:space:]]*:[^/?#@[:space:]]+@'
# The only way to write a plaintext hop: state that it stays on a private
# network, on the line itself, where a reviewer sees it.
PRIVATE_TRANSPORT_MARKER='# fiatless:private-transport'

# Credentials this repository ships on purpose, for the testnet demo stack
# only. Every one of them must stay inside the testnet fence.
BANNED_LITERALS=(
    'fiatless-runtime-local'
    'fiatless-admin-local'
    'fiatless-schema-owner-local'
    # The console secret the demo stack shipped before its local-secrets service generated one.
    'local-development-secret-change-me'
    'fiatless-local-admin-key'
    'fiatless-test-role'
    'a2tra2tra2tra2tra2tra2tra2tra2tra2tra2tra2s'
    '207628eb5920c122474d94eb01e4edecd3927832b14b2084ee0c19645516237d'
    'CHANGE_ME'
)

# Public test seed phrases: anyone can derive their keys, and bots drain their addresses. Matched in any
# case and spacing; internal/wallet/bip32.go lists the same phrases in the same order.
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

# bitcoin/bips' BIP39 English wordlist, byte for byte: a private seed is any run of these words with a valid checksum.
BIP39_WORDS=$ROOT/scripts/release/bip39-english.txt
BIP39_WORDS_SHA256=2f5eed53a4727b4bf8880d8f3f199efc90e58503646d9ff8eff3a2ed3b24dbda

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

# The docker compose this check is proven with: up to 2.40.2 it refused, with --no-interpolate, a short syntax that
# holds ${VAR:?message} (the migrate job's former migrations volume) as "too many colons"; the ports hold one too.
MINIMUM_COMPOSE=2.40.3
# Before 28.0.0 the Engine let hosts on the same network segment reach a port published on 127.0.0.1.
MINIMUM_ENGINE=28.0.0

# compose_version V prints V's major.minor.patch as one comparable number; it fails when V does not start with one.
compose_version() {
    [[ $1 =~ ^v?([0-9]{1,3})\.([0-9]{1,3})\.([0-9]{1,3}) ]] || return 1
    echo $(((10#${BASH_REMATCH[1]} * 1000 + 10#${BASH_REMATCH[2]}) * 1000 + 10#${BASH_REMATCH[3]}))
}

# PC9 reads docker compose's rendering through jq: a missing or old tool is named, never read as a broken composition.
require_tools() {
    local version found
    if ! docker compose version >/dev/null 2>&1; then
        fail "$1" "docker compose is not available (the Docker CLI with its Compose v2 plugin), so the composition
     cannot be rendered and checked. Install it and run this again"
        return 1
    fi
    version=$(docker compose version --short 2>/dev/null | head -n 1)
    if ! found=$(compose_version "$version") || ((found < $(compose_version "$MINIMUM_COMPOSE"))); then
        fail "$1" "docker compose reports version ${version:-none}, and this check needs $MINIMUM_COMPOSE or later: up to
     2.40.2 it refused, with --no-interpolate, a value that holds \${VAR:?message} beside a colon as \"too many
     colons\". Upgrade the Docker Compose plugin and run this again"
        return 1
    fi
    version=$(docker version --format '{{.Server.Version}}' 2>/dev/null | head -n 1)
    if ! found=$(compose_version "$version") || ((found < $(compose_version "$MINIMUM_ENGINE"))); then
        fail "$1" "the Docker Engine reports version ${version:-none}, and Fiatless needs $MINIMUM_ENGINE or later: before
     28.0.0 a port published on 127.0.0.1 answers hosts on the same network segment, past your TLS terminator. Run
     this against the Engine that runs Fiatless (DOCKER_HOST), upgraded if older, and run it again"
        return 1
    fi
    if ! command -v jq >/dev/null 2>&1; then
        fail "$1" "jq is not on PATH, so the rendered composition cannot be read. Install jq and run this again"
        return 1
    fi
}

# Each window of 12, 15, 18, 21 or 24 BIP39 words in a row, in any case and with anything but a letter between them:
# its file, its entropy as printf escapes, its checksum width and its checksum. With public set (the public phrases, each
# between spaces) it is the rule for the whole tree: a run ends at its line's end, as code sets words of the list side
# by side across lines, and a window inside a public phrase is left out. git_log=1 reads git log -p: the added lines.
SEED_WINDOWS='
    function bits(value, width,    out) {
        for (out = ""; width-- > 0; value = int(value / 2)) out = (value % 2) out
        return out
    }
    function flush(    n, start, k, all, entropy, p, sum, said) {
        for (n = 12; n <= 24 && n <= count; n += 3)
            for (start = 1; start + n - 1 <= count; start++) {
                if (public != "") {
                    said = " "
                    for (k = start; k < start + n; k++) said = said spelled[k] " "
                    if (index(public, said)) continue
                }
                all = ""
                for (k = start; k < start + n; k++) all = all bits(run[k], 11)
                entropy = ""
                for (p = 1; p <= n * 32 / 3; p += 8)
                    entropy = entropy "\\x" hex[substr(all, p, 4)] hex[substr(all, p + 4, 4)]
                sum = 0
                for (p = n * 32 / 3 + 1; p <= n * 11; p++) sum = 2 * sum + substr(all, p, 1)
                print file "\t" entropy "\t" n / 3 "\t" sum
            }
        count = 0
    }
    BEGIN {
        while ((getline word < words) > 0) number[word] = size++
        for (k = 0; k < 16; k++) hex[bits(k, 4)] = substr("0123456789abcdef", k + 1, 1)
    }
    # A line a commit added is read under the commit and its path; every other line of the log ends a run.
    git_log && /^commit / { flush(); commit = substr($2, 1, 12); next }
    git_log && /^diff / { flush(); hunk = 0; next }
    git_log && /^@@/ { flush(); hunk = 1; next }
    git_log && !hunk { if (/^\+\+\+ b\//) file = commit " " substr($0, 7); next }
    git_log && !/^\+/ { flush(); next }
    git_log { $0 = substr($0, 2) }
    !git_log && FNR == 1 { flush(); file = FILENAME }
    {
        text = tolower($0)
        gsub(/[^a-z]+/, " ", text)
        n = split(text, token, " ")
        for (k = 1; k <= n; k++)
            if (token[k] in number) { run[++count] = number[token[k]]; spelled[count] = token[k] }
            else flush()
    }
    public != "" { flush() }
    END { flush() }
'

# seed_checksums prints, once, each file of SEED_WINDOWS' output with a window whose checksum is valid.
seed_checksums() {
    local file entropy width sum digest
    local -A seen=()
    while IFS=$'\t' read -r file entropy width sum; do
        [[ -z ${seen[$file]:-} ]] || continue
        digest=$(printf '%b' "$entropy" | sha256sum)
        if ((16#${digest:0:2} >> (8 - width) == sum)); then
            seen[$file]=1
            printf '%s\n' "$file"
        fi
    done
}

# seed_files [PUBLIC] reads NUL-separated paths and prints each file holding a seed phrase: names, never words. PUBLIC,
# the public phrases each between spaces, makes it the rule for the whole tree.
seed_files() { LC_ALL=C xargs -0 -r awk -v words="$BIP39_WORDS" -v public="${1:-}" "$SEED_WINDOWS" | seed_checksums; }

# seed_history PUBLIC prints the commit and the path of each seed phrase a commit reachable from HEAD added, by the rule
# for the whole tree: a later commit that removes it does not take it out of what goes public.
seed_history() {
    git -C "$ROOT" log -p -U0 --no-color --no-ext-diff --no-textconv --src-prefix=a/ --dst-prefix=b/ \
        --format='commit %H' HEAD 2>/dev/null |
        LC_ALL=C awk -v words="$BIP39_WORDS" -v public="$1" -v git_log=1 "$SEED_WINDOWS" | seed_checksums
}

# env_value strips a trailing comment and surrounding whitespace from an
# assignment line's value. Leading whitespace goes first: compose reads KEY= # x as the value "# x".
env_value() {
    local value=${1#*=}
    value=$(printf '%s' "$value" | sed -E 's/^[[:space:]]+//; s/[[:space:]]+#.*$//; s/[[:space:]]+$//')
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

    local stage block user binary
    for stage in omnibus; do
        block=$(dockerfile_stage "$stage")
        if [[ -z $block ]]; then
            fail PC2 "the Dockerfile declares no '$stage' stage"
            continue
        fi

        user=$(printf '%s\n' "$block" | awk 'toupper($1) == "USER" { print $2 }' | tail -n 1)
        if [[ -z $user ]]; then
            fail PC2 "stage '$stage' never switches away from root; a container escape starts as uid 0"
        elif [[ $user == root || $user == 0 || $user == 0:* ]]; then
            fail PC2 "stage '$stage' runs as root"
        fi

        if ! grep -qE '^[[:space:]]*HEALTHCHECK' <<<"$block"; then
            fail PC2 "stage '$stage' declares no HEALTHCHECK, so a deployment that forgets to
     define a probe reports a wedged container as running"
        fi

        # Exec makes a process that runs a binary its user cannot read not dumpable from its first instruction.
        binary=$(printf '%s\n' "$block" | awk 'toupper($1) == "COPY" && $(NF-1) == "/out/fiatless"')
        if [[ $(grep -c . <<<"$binary") != 1 || $binary != *' --chmod=0111 '* || $binary == *--chown* ]]; then
            fail PC2 "stage '$stage' must copy the api's binary once, root's and execute-only: COPY --chmod=0111
     /out/fiatless, with no --chown. A process of the api's uid reads the environment of any process
     that runs a binary it can read, the api's seeds with each command's"
        fi
    done

    # What the image holds is root's, and the composition keeps it so at run time.
    local rendered loose
    if require_file PC2 "$PROD_COMPOSE" && require_tools PC2; then
        if ! rendered=$(docker compose -f "$PROD_COMPOSE" --profile '*' config --no-interpolate \
            --no-path-resolution --format json 2>/dev/null); then
            fail PC2 "docker compose cannot render ${PROD_COMPOSE#"$ROOT"/}, so how its services run cannot be checked"
        elif ! loose=$(printf '%s' "$rendered" | jq -r '.services as $all | ("api", "admin", "migrate") |
            select(($all[.] // {}) | .read_only == true and ((.cap_drop // []) | index("ALL")) != null and
                ((.security_opt // []) | index("no-new-privileges:true")) != null | not)'); then
            fail PC2 "the rendered composition is not the JSON this check reads"
        elif [[ -n $loose ]]; then
            fail PC2 "a production service can write its image, keeps a capability or can gain privileges. Run it with
     read_only: true (tmpfs for what it writes), cap_drop: [ALL] and security_opt: [no-new-privileges:true]:
$(printf '%s\n' "$loose" | sed 's/^/     services./')"
        fi
    fi

    note PC2 "the image is non-root with its health check and an execute-only api binary, and every service runs it read-only with no capability" "$entered"
}

# ---------------------------------------------------------------------------
# PC3 — demo credentials stay inside the testnet fence
# ---------------------------------------------------------------------------
check_credential_containment() {
    local entered=$FAILURES
    local -a surfaces=()
    local candidate
    # The image also ships admin-start.sh, its start scripts, the api's static files and its migrations as they are;
    # operators run fiatless-cli.
    for candidate in "$PROD_DIR" "$DOCKERFILE" "$ADMIN_START" "$DEPLOY_DIR/omnibus" "$DEPLOY_DIR/fiatless-cli" \
        "$STATIC_DIR" "$MIGRATIONS_DIR" "$ROOT/scripts" "$ROOT/.github" "$DOCS_SITE"; do
        [[ -e $candidate ]] && surfaces+=("$candidate")
    done

    local -a patterns=()
    local literal
    for literal in "${BANNED_LITERALS[@]}"; do patterns+=(-e "$literal"); done

    # This script holds the lists it bans, so its own copy is skipped, by path: a namesake elsewhere is read.
    local self_copy=$ROOT/scripts/release/${SELF##*/}
    # Every file every scan below reads, once, NUL-separated.
    local listed
    listed=$(mktemp) || { fail PC3 "could not list the production surface"; return; }
    find -L "${surfaces[@]}" \( "${DOCS_SITE_UNTRACKED[@]}" \) -prune -o -type f ! -path "$self_copy" -print0 \
        2>/dev/null >"$listed"
    local hits
    # Files with a NUL byte are read as text.
    hits=$(LC_ALL=C xargs -0 -r grep -Han -F "${patterns[@]}" <"$listed" 2>/dev/null | cut -d: -f1,2)
    if [[ -n $hits ]]; then
        fail PC3 "a demo/testnet credential appears on the production surface. Remove it:
$(printf '%s\n' "$hits" | sed "s|$ROOT/||" | sed 's/^/     /')"
    fi

    # In any case, spacing or punctuation (a numbered list, a comment per word), across lines too: anyone reads the
    # seed back from each such spelling.
    local spelled
    spelled=$(LC_ALL=C xargs -0 -r awk -v phrases="$(printf '%s\n' "${PUBLIC_PHRASES[@]}")" '
            BEGIN {
                n = split(phrases, phrase, "\n")
                for (i = 1; i <= n; i++) if (length(phrase[i]) > width) width = length(phrase[i])
            }
            FNR == 1 { tail = "" }
            FILENAME in found { next }
            {
                text = tail " " tolower($0)
                gsub(/[^a-z]+/, " ", text)
                for (i = 1; i <= n; i++) if (index(text, phrase[i])) { found[FILENAME] = 1; print FILENAME; next }
                tail = substr(text, length(text) - width + 1)
            }' <"$listed")
    if [[ -n $spelled ]]; then
        fail PC3 "a public test seed phrase appears on the production surface, in some case and spacing.
     Remove it: a production seed is generated fresh and offline, and reaches the api only through
     its operator-rendered env_file:
$(printf '%s\n' "$spelled" | sed "s|^$ROOT/||" | sed 's/^/     /')"
    fi

    # A private seed too, under any name, in a comment or in a message: its checksum gives it away. Every tracked file
    # and every line the history added go public too, so they take the rule for the whole tree, which lets tests keep
    # the public phrases. Outside a checkout of its own the root is read whole, but for what no checkout tracks.
    local seeds='' tree='' history='' public
    public=$(printf ' %s \n' "${PUBLIC_PHRASES[@]}")
    if [[ ! -f $BIP39_WORDS || $(sha256sum <"$BIP39_WORDS") != "$BIP39_WORDS_SHA256  -" ]]; then
        fail PC3 "${BIP39_WORDS#"$ROOT"/} is missing or is not bitcoin/bips' BIP39 English wordlist, so no seed phrase
     can be recognised. Restore it: git checkout -- ${BIP39_WORDS#"$ROOT"/}"
    else
        seeds=$(grep -zvxF -- "$BIP39_WORDS" <"$listed" | seed_files)
        if [[ $(git -C "$ROOT" rev-parse --show-toplevel 2>/dev/null) -ef $ROOT ]]; then
            tree=$(git -C "$ROOT" ls-files -z | while IFS= read -r -d '' path; do
                [[ -f $ROOT/$path && ! -L $ROOT/$path ]] && printf '%s\0' "$ROOT/$path"
            done | seed_files "$public")
            if git -C "$ROOT" rev-parse -q --verify HEAD >/dev/null && ! history=$(seed_history "$public"); then
                fail PC3 "git log could not read the history from HEAD, so no commit was read for a seed phrase"
            fi
        else
            tree=$(find "$ROOT" \( "${DOCS_SITE_UNTRACKED[@]}" -o -name .git -o -name node_modules \) -prune -o \
                -type f -print0 | seed_files "$public")
        fi
    fi
    rm -f "$listed"
    if [[ -n $seeds ]]; then
        fail PC3 "a BIP39 seed phrase (12 to 24 English words with a valid checksum, in some case and spacing) appears
     on the production surface. Remove it, and if it is a real seed, treat it as exposed and move its funds to a fresh
     one: a production seed reaches the api only through its operator-rendered env_file:
$(printf '%s\n' "$seeds" | sed "s|^$ROOT/||" | sed 's/^/     /')"
    fi
    if [[ -n $tree ]]; then
        fail PC3 "a BIP39 seed phrase (12 to 24 English words with a valid checksum on one line, in some case and
     spacing) is in a file of this repository, which goes public with it. Remove it, and if it is a real seed, treat it
     as exposed and move its funds to a fresh one; a test takes one of the public test phrases instead:
$(printf '%s\n' "$tree" | sed "s|^$ROOT/||" | sed 's/^/     /')"
    fi
    if [[ -n $history ]]; then
        fail PC3 "a BIP39 seed phrase is in a commit of this repository's history, which goes public with it although a
     later commit removed it. Rewrite the history before it is pushed, and if it is a real seed, treat it as exposed and
     move its funds to a fresh one (commit, path):
$(printf '%s\n' "$history" | sed 's/^/     /')"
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
     an unset password is what makes first boot mint a strong credential, shown once in the
     console's log, instead of shipping one"
        fi
        # Its local-secrets service generates these per install; a value here would ship one to every install.
        if grep -qE "^[[:space:]]*(-[[:space:]]*)?[\"']?(ADMINFORTH_SECRET|WEBHOOK_SIGNING_KEY)[\"']?[[:space:]]*[:=]" \
            "$LOCAL_COMPOSE"; then
            fail PC3 "the demo compose stack sets ADMINFORTH_SECRET or WEBHOOK_SIGNING_KEY itself; read each from
     the file its local-secrets service generates on first start (the _FILE setting), so no stack ships one"
        fi
    fi

    # An override is layered over the demo stack, so its MODE wins.
    local stack_file
    for stack_file in "$DEPLOY_DIR"/local/*.yml; do
        [[ -f $stack_file ]] || continue
        if awk '/^[[:space:]]*MODE:/ && !/^[[:space:]]*MODE:[[:space:]]*testnet[[:space:]]*$/ { found = 1 }
                END { exit !found }' "$stack_file"; then
            fail PC3 "${stack_file#"$ROOT"/} sets MODE to something other than testnet; layered over the
     demo stack it would make the test API key that stack ships (payouts:write through
     nile.override.yml) a mainnet credential"
        fi
    done

    if ! grep -qxE 'application/deploy/local/?' "$DOCKERIGNORE" 2>/dev/null; then
        fail PC3 "the image build context does not exclude application/deploy/local, so a COPY could carry
     the demo stack's compose files, its test API key and its gitignored .env into a production
     image; list application/deploy/local in ${DOCKERIGNORE#"$ROOT"/}"
    fi


    note PC3 "demo credentials are confined to the testnet-fenced stack, no seed phrase is on the production surface, and no seed but a public test phrase is in a file or a commit" "$entered"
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
    # is exactly the key this must catch; `- KEY=value` and a quoted key also assign. Names match in any case.
    # A required input counts too: compose prints its message when the input is missing, so it must never hold one.
    literal_secret=$(grep -niE "^[[:space:]]*(-[[:space:]]+)?[\"']?[A-Za-z0-9_]*$SECRET_KEY_NAME_RE[\"']?[[:space:]]*[:=][[:space:]]*[^[:space:]]" <<<"$body")
    if [[ -n $literal_secret ]]; then
        fail PC4 "the production composition assigns a secret-shaped key a value or a required input. Supply it
     through the operator-rendered env_file instead:
$(printf '%s\n' "$literal_secret" | cut -d: -f1 | sed 's/^/     line /')"
    fi

    # One spelling, as for ports: a literal path lets a file in this repository supply secrets.
    local env_files
    env_files=$(awk -v quotes="\"'" '
        function check(entry) {
            if (index(quotes, substr(entry, 1, 1)) > 0) entry = substr(entry, 2, length(entry) - 2)
            if (entry !~ /^\$\{[A-Za-z_][A-Za-z0-9_]*:\?[^}]*\}$/) print "line " NR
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
    # RUN writes into a layer. Continuations join as BuildKit joins them, over comment and empty lines and at
    # the end of the file. admin-start.sh is the admin image's entrypoint.
    local baked_secret candidate
    local -a image_sources=()
    for candidate in "$DOCKERFILE" "$ADMIN_START"; do
        [[ -f $candidate ]] && image_sources+=("$candidate")
    done
    if [[ ${#image_sources[@]} -gt 0 ]]; then
        baked_secret=$(awk -v secret="[^A-Za-z0-9_][A-Za-z0-9_]*$SECRET_KEY_NAME_RE[^A-Za-z0-9_]" '
            # BuildKit and sh drop quotes and backslashes from a name, and BuildKit expands $ in an ENV, ARG or
            # LABEL key. Names match in any case.
            function refused(text,    plain, n, word, i, k, key) {
                text = toupper(text)
                plain = text
                gsub(/["\047\\]/, "", plain)
                if ((" " text " ") ~ secret || (" " plain " ") ~ secret) return 1
                n = split(text, word)
                k = (toupper(word[1]) == "ONBUILD") ? 2 : 1
                if (toupper(word[k]) !~ /^(ENV|ARG|LABEL)$/) return 0
                for (i = k + 1; i <= n; i++) {
                    key = word[i]
                    if (i > k + 1 && !index(key, "=")) continue
                    sub(/=.*/, "", key)
                    if (index(key, "$")) return 1
                }
                return 0
            }
            function flush() {
                if (joined && refused(line)) print file " line " start
                joined = 0
                line = ""
            }
            /^[[:space:]]*#/ { next }
            joined && /^[[:space:]]*$/ { next }
            {
                if (!joined) { start = FNR; file = FILENAME }
                line = line $0
                joined = 1
            }
            line ~ /\\[[:space:]]*$/ { sub(/\\[[:space:]]*$/, "", line); next }
            { flush() }
            END { flush() }
        ' "${image_sources[@]}")
    fi
    if [[ -n $baked_secret ]]; then
        fail PC4 "the Dockerfile or admin-start.sh names a secret-shaped variable outside a comment, also as
     BuildKit and sh read a name with its quotes and backslashes dropped, or builds an ENV, ARG or LABEL
     key from \$, so the image or its build history carries it to everyone who pulls it. Remove it; each
     service reads its secrets at run time from its operator-rendered env_file:
$(printf '%s\n' "$baked_secret" | sed "s|^$ROOT/||" | sed 's/^/     /')"
    fi
    # A different escape character would hide a continuation from the join above.
    if [[ -f $DOCKERFILE ]] && grep -qiE '^[[:space:]]*#[[:space:]]*escape[[:space:]]*=' "$DOCKERFILE"; then
        fail PC4 "the Dockerfile sets an escape parser directive. Remove it: this contract reads the
     Dockerfile with the default backslash escape"
    fi
    # A default, or a name built at run time, is how a value reaches the admin unseen: only NODE_ENV's expands.
    local start_expansion
    if [[ -f $ADMIN_START ]]; then
        start_expansion=$(sed -E 's/^[[:space:]]*#.*$//; s/\$\{NODE_ENV:-production\}//g' "$ADMIN_START" |
            grep -n '[$`]' | cut -d: -f1)
    fi
    if [[ -n $start_expansion ]]; then
        fail PC4 "admin-start.sh expands a variable or a command beyond \${NODE_ENV:-production}; every setting
     comes from the operator-rendered env_file:
$(printf '%s\n' "$start_expansion" | sed 's/^/     line /')"
    fi

    # No process starts without these on any network, so the interface must ask for them.
    local required
    for required in API_AUTH_KEYS_JSON WEBHOOK_SIGNING_KEY; do
        if ! grep -qE "^$required=" "$PROD_ENV"; then
            fail PC4 "the operator interface (${PROD_ENV#"$ROOT"/}) does not declare $required, which the
     api and every command refuse to start without"
        fi
    done

    # Compose also reads export KEY=, KEY = value, an indented KEY= and KEY: value, which the rules below skip.
    local env_file misspelled
    for env_file in "$PROD_ENV" "$FIXTURE_ENV"; do
        misspelled=$(awk '!/^[[:space:]]*$/ && !/^[[:space:]]*#/ && !/^[A-Za-z_][A-Za-z0-9_]*=/ { print "line " FNR }' \
            "$env_file")
        if [[ -n $misspelled ]]; then
            fail PC4 "${env_file#"$ROOT"/} holds a line that is not blank, a comment or KEY=value, which compose
     may still read as a setting. Write each setting as KEY=value from the start of its line:
$(printf '%s\n' "$misspelled" | sed 's/^/     /')"
        fi
    done

    # A last line with no newline is still a setting. Names match in any case.
    local line key value placeholder='^(https|wss)://REPLACE-WITH-[A-Z0-9-]+$'
    while IFS= read -r line || [[ -n $line ]]; do
        [[ $line =~ ^[A-Za-z_][A-Za-z0-9_]*= ]] || continue
        key=${line%%=*}
        value=$(env_value "$line")
        if [[ ${key^^} =~ $SECRET_KEY_RE && -n $value ]]; then
            fail PC4 "$key carries a value in the production reference. Every secret is empty
     there: a secret with a value in the repository is a secret that ships."
        elif [[ $value =~ $URL_PASSWORD_RE ]]; then
            fail PC4 "$key carries a URL with a password in the production reference. Keep a placeholder
     there: the operator's secret manager renders the real URL into the env_file."
        # The admin's hop to the api is the composition's own address, not an operator's endpoint.
        elif [[ ${key^^} =~ (_URL|_PROFILES_JSON)$ && -n $value && ! $value =~ $placeholder &&
            "$key=$value" != 'FIATLESS_BASE_URL=http://api:8080' ]]; then
            fail PC4 "$key holds an endpoint in the production reference, where a provider's key often sits in its path
     or query. Leave it empty or write a scheme and a REPLACE-WITH- host; the operator's secret manager renders the
     real value into the env_file."
        fi
    done <"$PROD_ENV"

    while IFS= read -r line || [[ -n $line ]]; do
        [[ $line =~ ^[A-Za-z_][A-Za-z0-9_]*= ]] || continue
        key=${line%%=*}
        value=$(env_value "$line")
        [[ -z $value ]] && continue
        if [[ ${key^^} =~ $SECRET_KEY_RE || ${key^^} =~ $URL_KEY_RE || ${key^^} =~ _IMAGE$ ]]; then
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
# PC5 — transport admission
# ---------------------------------------------------------------------------
check_transport_admission() {
    local entered=$FAILURES
    require_file PC5 "$PROD_ENV" || return
    require_file PC5 "$PROD_COMPOSE" || return

    local line key value
    local -A seen=()
    while IFS= read -r line || [[ -n $line ]]; do
        [[ $line =~ ^[A-Za-z_][A-Za-z0-9_]*= ]] || continue
        key=${line%%=*}
        value=$(env_value "$line")
        seen[$key]=$value

        if [[ $key == MODE && $value != mainnet ]]; then
            fail PC5 "the production reference sets MODE to something other than mainnet; it describes a mainnet
     deployment"
        fi
        if [[ $key == DATABASE_SSLMODE && $value != verify-full ]]; then
            fail PC5 "DATABASE_SSLMODE is not verify-full; the api refuses anything weaker on every network"
        fi
        if [[ $key =~ $URL_KEY_RE && -n $value ]]; then
            if [[ $value != https://* && $value != wss://* && $line != *"$PRIVATE_TRANSPORT_MARKER"* ]]; then
                fail PC5 "$key is not admitted. Endpoints must be https:// or wss://, or
     the line must declare '$PRIVATE_TRANSPORT_MARKER' to state that the hop never leaves a
     private network."
            fi
        fi
        if [[ ($value == *http://* || $value == *ws://*) && $line != *"$PRIVATE_TRANSPORT_MARKER"* ]]; then
            fail PC5 "$key uses a plaintext scheme with no private-transport declaration"
        fi
        # AI clients' OAuth sign-ins return codes and tokens there.
        if [[ $key == CONSOLE_PUBLIC_ORIGIN && -n $value && $value != https://* ]]; then
            fail PC5 "CONSOLE_PUBLIC_ORIGIN is not an https origin; the console's MCP and OAuth URLs are built from it"
        fi
    done <"$PROD_ENV"
    if [[ ${seen[CONSOLE_PUBLIC_ORIGIN]+set} != set ]]; then
        fail PC5 "the production reference does not declare CONSOLE_PUBLIC_ORIGIN, the console's https origin for AI
     clients"
    fi

    local required_value
    for required_value in \
        'MODE=mainnet' \
        'DATABASE_SSLMODE=verify-full' \
        'TRON_NODE_TLS=true' \
        'EVM_DYNAMIC_ALLOW_PRIVATE_ENDPOINTS=false'; do
        key=${required_value%%=*}
        value=${required_value#*=}
        if [[ ${seen[$key]+set} != set ]]; then
            fail PC5 "the production reference does not declare $key; $required_value is part of
     transport admission"
        elif [[ ${seen[$key]} != "$value" ]]; then
            fail PC5 "$key is not set as transport admission requires: $required_value"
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
            if (entry !~ /^127\.0\.0\.1:/) print "line " NR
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

    note PC5 "transport admission is declared for ingress, database, nodes and indexers" "$entered"
}

# ---------------------------------------------------------------------------
# PC6 — deployment and migration contract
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

    if ! grep -qE "^[[:space:]]{2}migrate:" <<<"$body"; then
        fail PC6 "the production composition has no 'migrate' service; a schema change is a job, not a
     side effect of application start"
    fi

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
        if ! grep -qx "$name" <<<"$declared"; then
            fail PC6 "the production composition requires $name, which the operator interface
     (${PROD_ENV#"$ROOT"/}) never declares. An input nobody documented is an input nobody
     supplies."
        fi
    done <<<"$used"

    note PC6 "migration is a job, and every deployment input is a declared, required digest/value" "$entered"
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
    require_tools PC9 || return

    local rendered found
    if ! rendered=$(docker compose -f "$PROD_COMPOSE" --profile '*' config --no-interpolate \
        --no-path-resolution --format json 2>/dev/null); then
        fail PC9 "docker compose cannot render ${PROD_COMPOSE#"$ROOT"/}, so the values it passes cannot
     be checked. See why: docker compose -f compose.yml --profile '*' config --no-interpolate"
        return
    fi
    if ! found=$(printf '%s' "$rendered" | jq -r --arg password "$URL_PASSWORD_RE" '
        def required: type == "string" and test("^\\$\\{[A-Za-z_][A-Za-z0-9_]*:\\?[^}]*\\}$");
        def named: if test("^[A-Za-z_][A-Za-z0-9_]*$") then . else "(a key that is not a variable name)" end;
        def has_password: type == "string" and test($password);
        def dsn_file: "/run/secrets/fiatless_migrate/database-url";
        [(.services // {} | to_entries[] | .key as $service | .value as $spec |
            (($spec.environment // {}) |
                if type == "array" then .[] | tostring | split("=") |
                    {key: .[0], value: (if length > 1 then .[1:] | join("=") else null end)}
                else to_entries[] end |
                select((.value | required) or $service == "migrate" and
                    .key == "FIATLESS_MIGRATION_DATABASE_URL_FILE" and .value == dsn_file | not) |
                "services.\($service).environment.\(.key | named)"),
            (($spec.env_file // []) | if type == "array" then .[] else . end |
                if type == "object" then .path else . end |
                select(required | not) | "services.\($service).env_file"),
            # Only these fields: the image owns users, and every health check, entrypoint and init but those of the api
            # and the migrate job, nothing is built here, and no service shares a host namespace or loosens its
            # isolation (network_mode: host would pass ports by).
            ($spec | keys[] | select(IN("depends_on", "env_file", "environment", "image", "networks", "ports",
                    "profiles", "restart", "secrets", "stop_grace_period", "read_only", "tmpfs", "cap_drop",
                    "security_opt") or ($service | IN("migrate", "admin")) and . == "command" or
                ($service | IN("api", "migrate")) and IN("entrypoint", "init", "healthcheck") | not) |
                "services.\($service).\(if test("^[a-z_]+$") then . else "(an extension key)" end)"),
            # The isolation fields only tighten: a read-only root, tmpfs paths, and no new privileges.
            (select($spec | has("read_only") and .read_only != true) | "services.\($service).read_only"),
            (($spec.tmpfs // []) | if type == "array" then .[] else . end | select(type != "string") |
                "services.\($service).tmpfs"),
            (($spec.security_opt // []) | .[] | select(. != "no-new-privileges:true") | "services.\($service).security_opt"),
            # A secret mounts at /run/secrets/<name>, never over a file the image owns.
            (($spec.secrets // []) | if type == "array" then .[] else . end |
                select(type == "string" or (type == "object" and ((keys - ["source", "target"]) | length) == 0 and
                    (.source | type) == "string" and (.target == null or .target == "/run/secrets/\(.source)")) | not) |
                "services.\($service).secrets"),
            # Every account on the host reads the arguments of a process, and docker inspect the environment: the DSN
            # of the schema owner comes from a file in the secrets of the job.
            (select($service == "migrate") | ($spec.command // []) |
                if type == "array" then .[] else . end | select(. == "migrate" or . == "up" | not) |
                "services.\($service).command"),
            (select($service == "migrate" and ($spec.environment // {} | if type == "object" then
                .FIATLESS_MIGRATION_DATABASE_URL_FILE else null end) != dsn_file) |
                "services.migrate.environment.FIATLESS_MIGRATION_DATABASE_URL_FILE"),
            # The api and the migrate job are PID 1 themselves, so neither is dumpable and no init, the image or the
            # daemon one, holds their seeds or secret files where their own uid reads them. The api takes no word. The
            # console runs its part alone: with no command the image runs every part, the console beside the seeds of
            # the api.
            (select(($service | IN("api", "migrate")) and $spec.entrypoint != ["/app/fiatless"]) |
                "services.\($service).entrypoint"),
            (select(($service | IN("api", "migrate")) and $spec.init != false) | "services.\($service).init"),
            # Docker runs a probe in the container as its uid, with every secret it holds: none runs in either.
            (select(($service | IN("api", "migrate")) and $spec.healthcheck != {disable: true}) |
                "services.\($service).healthcheck"),
            (select($service == "admin" and $spec.command != ["console"]) | "services.admin.command")),
        ((.configs // {}) | to_entries[] | select(.value.content != null) | "configs.\(.key)"),
        # A secret is a file or directory the operator supplies: no inline content, environment or external source.
        ((.secrets // {}) | to_entries[] |
            select((.value | type) != "object" or ((.value | keys - ["file", "name"]) | length) != 0 or
                (.value.file | required | not)) | "secrets.\(.key | named)"),
        ((paths(has_password), (paths | select(.[-1] | has_password))) |
            .[0:(if .[0] == "services" then 3 else 2 end)] |
            map(tostring | if test("^[A-Za-z0-9_.-]+$") then . else "(a key that is not a name)" end) |
            join("."))] | unique[]'); then
        fail PC9 "the rendered composition is not the JSON this check reads"
        return
    fi
    if [[ -n $found ]]; then
        fail PC9 "the production composition passes a value where only a required input belongs, or sets a field
     the contract does not allow. As compose renders it, every environment value and env_file path but the
     migrate job's DSN file is exactly one \${VAR:?message}; a service sets only image, env_file, environment,
     ports, depends_on, restart,
     profiles, networks, secrets, stop_grace_period, read_only: true, tmpfs, cap_drop and no-new-privileges:true,
     so none builds an image, sets a user or a hook, or a health check, an entrypoint or init but the api's
     and migrate's, shares the host's network, process or IPC namespace, or gains a privilege or capability;
     the api's and migrate's entrypoint is /app/fiatless alone, with init: false, so each is PID 1, and their
     health check is disable: true alone, so no probe runs beside their seeds or secret files; the api takes
     no command, the admin's command is console,
     and migrate's is migrate and up, its DSN read from FIATLESS_MIGRATION_DATABASE_URL_FILE,
     /run/secrets/fiatless_migrate/database-url, the one environment value that is a path; a
     service's secret mounts at /run/secrets/<name>, and each secret is a
     file: \${VAR:?message} with no content, environment or external source; no config carries inline content;
     and nothing holds a URL with a password. Remove the field, or supply the value through the
     operator-rendered env_file:
$(printf '%s\n' "$found" | sed 's/^/     /')"
    fi

    note PC9 "every service takes its values through required inputs and sets only the fields the contract allows, as docker compose renders them, and the api and the migrate job run as PID 1 with no probe" "$entered"
}

# ---------------------------------------------------------------------------
# PC10 — the documented commands print no secret
# ---------------------------------------------------------------------------
# A whole `docker compose config` render inlines every env_file value, the seed phrases with it. An interactive bash
# reads ~/.bashrc, so a "clean" shell started without --norc brings back what the profile exports. Every code form is
# read: blocks fenced with ``` or ~~~, blocks indented four spaces or a tab after a blank line (their lines joined over
# a trailing \ or |, comments included), and inline code spans, also across a line break; prose outside code is not.
# Each is split at ;, &, && and || and every command judged alone. The render stays off the terminal only through
# compose's own summary flags, none set false, or its stdout sent to /dev/null; 2>/dev/null hides stderr alone. A jq
# read passes only for one field of one service, from a list that holds no value: a service's environment holds every
# secret. A variable as the command word may hold compose.
check_runbook_commands() {
    local entered=$FAILURES found
    if [[ ! -d $DOCS_SITE ]]; then
        fail PC10 "missing ${DOCS_SITE#"$ROOT"/}, so no documented command can be checked"
        return
    fi
    # The docs site's pages, and the repository's README and CONTRIBUTING.
    found=$({ find "$DOCS_SITE" \( "${DOCS_SITE_UNTRACKED[@]}" \) -prune -o -type f -name '*.md' -print0
        for page in README.md CONTRIBUTING.md; do [[ -f $ROOT/$page ]] && printf '%s\0' "$ROOT/$page"; done
    } | LC_ALL=C xargs -0 -r awk '
        function report(file, line, why) { print file " line " line ": " why }
        function judge(text, file, line,    n, i, part, head, cut) {
            gsub(/&>/, "\001", text); gsub(/>&/, "\002", text); gsub(/\|&/, "\003", text); gsub(/\|\|/, ";", text)
            gsub(/&/, ";", text)
            n = split(text, part, ";")
            for (i = 1; i <= n; i++) {
                gsub(/\001/, "\\&>", part[i]); gsub(/\002/, ">\\&", part[i]); gsub(/\003/, "|\\&", part[i])
                if (part[i] ~ /env[[:space:]]+-i[[:space:]]/ && part[i] ~ /[[:space:]]bash([[:space:]]|$)/ &&
                    !(part[i] ~ /--noprofile/ && part[i] ~ /--norc/))
                    report(file, line, "starts a bash that reads the profile and ~/.bashrc")
                # Compose sees only the words before the first pipe.
                cut = index(part[i], "|"); head = cut ? substr(part[i], 1, cut - 1) : part[i]
                if (head !~ /(^|[^A-Za-z0-9_.-])docker(-|([[:space:]]+[^[:space:]]+)*[[:space:]]+)compose([[:space:]]|$)/ &&
                    head !~ /^[[:space:](]*[\042\047]?\$\{?[A-Za-z_][A-Za-z0-9_]*\}?[\042\047]?[[:space:]]/) continue
                if (head !~ /(^|[^A-Za-z0-9_.-])(config|convert)([^A-Za-z0-9_.-]|$)/) continue
                if ((head ~ /[[:space:]](--quiet|-q|--images|--services|--profiles|--volumes|--networks|--hash)([[:space:]=]|$)/ &&
                    head !~ /[[:space:]](--quiet|-q|--images|--services|--profiles|--volumes|--networks)=[\042\047]?(0|f|F|false|FALSE|False)[\042\047]?([[:space:]]|$)/) ||
                    head ~ /(^|[[:space:]])(1?>>?|&>>?|>&)[[:space:]]*\/dev\/null([^A-Za-z0-9_.\/-]|$)/) continue
                if (part[i] ~ /--format[[:space:]=]+json[^|]*\|[[:space:]]*jq[[:space:]]+(-[A-Za-z]+[[:space:]]+)*[\042\047]?\.services\.[A-Za-z0-9_-]+\.(image|volumes|ports|profiles|networks|depends_on)([^A-Za-z0-9_]|$)/ &&
                    part[i] !~ /\.services\..*\.services\./ && part[i] !~ /\|[[:space:]]*jq[^|]*,/) continue
                report(file, line, "prints the whole render")
            }
        }
        function lines(s) { return gsub(/\n/, "", s) }
        function flush() { if (command != "") judge(command, cfile, cline); command = "" }
        # Inline code spans of a paragraph: a run of backticks up to the next run of the same length.
        function spans(    text, line, n, rest, span, unclosed, start) {
            text = paragraph; line = pline; paragraph = ""
            while (match(text, /`+/)) {
                n = RLENGTH; line += lines(substr(text, 1, RSTART - 1)); text = substr(text, RSTART + n)
                rest = text; span = ""; unclosed = 1
                while (match(rest, /`+/)) {
                    span = span substr(rest, 1, RSTART - 1)
                    if (RLENGTH == n) { unclosed = 0; rest = substr(rest, RSTART + n); break }
                    span = span substr(rest, RSTART, RLENGTH); rest = substr(rest, RSTART + RLENGTH)
                }
                if (unclosed) continue
                start = line; line += lines(span); gsub(/\n/, " ", span)
                judge(span, pfile, start); text = rest
            }
        }
        FNR == 1 { flush(); if (paragraph != "") spans(); fence = ""; indented = 0; blank = 1 }
        fence != "" {
            closer = $0; sub(/^[[:space:]]+/, "", closer); sub(/[[:space:]]+$/, "", closer)
            if (length(closer) >= length(fence) && closer ~ (substr(fence, 1, 1) == "`" ? "^`+$" : "^~+$")) {
                flush(); fence = ""; blank = 0; next
            }
        }
        fence == "" && match($0, /^[[:space:]]*(```+|~~~+)/) {
            opener = substr($0, RSTART, RLENGTH); flush(); if (paragraph != "") spans()
            fence = opener; sub(/^[[:space:]]+/, "", fence); indented = 0; next
        }
        fence == "" && /^[[:space:]]*$/ { flush(); if (paragraph != "") spans(); blank = 1; next }
        fence == "" && !((blank || indented) && /^(    |\t)/) {
            flush(); indented = 0; blank = 0
            if (paragraph == "") { pfile = FILENAME; pline = FNR; paragraph = $0 } else paragraph = paragraph "\n" $0
            next
        }
        {
            if (fence == "") { indented = 1; blank = 0 }
            if (command == "") { cfile = FILENAME; cline = FNR }
            command = command " " $0
            if ($0 !~ /(\\|\|)[[:space:]]*$/) flush()
        }
        END { flush(); if (paragraph != "") spans() }')
    if [[ -n $found ]]; then
        fail PC10 "a documented command prints the composition's whole render, which inlines every env_file value, the seed
     phrases with it, or starts a \"clean\" shell that reads ~/.bashrc and brings back what it exports. Validate with
     config --quiet, read images with config --images and one field with config --format json | jq, and start the
     shell with env -i ... bash --noprofile --norc:
$(printf '%s\n' "$found" | sed "s|^$ROOT/||" | sed 's/^/     /')"
    fi

    note PC10 "no documented command prints the whole compose render or starts a shell that reads the profile" "$entered"
}

# ---------------------------------------------------------------------------
# PC11 — base and scanner images are pinned by digest, and the console's bundle waits a release out
# ---------------------------------------------------------------------------
# A tag can be moved to other bytes between two builds; a digest cannot. The Dockerfile's syntax frontend runs at
# build time too. CI's scanner images run with the Docker socket mounted; security.yml holds the one that gates.
check_pinned_images() {
    local entered=$FAILURES found
    require_file PC11 "$DOCKERFILE" || return
    require_file PC11 "$CI_WORKFLOWS/ci.yml" || return
    require_file PC11 "$CI_WORKFLOWS/security.yml" || return

    found=$(awk '
        function pinned(ref) { return ref ~ /@sha256:[0-9a-f]{64}$/ }
        tolower($0) ~ /^#[[:space:]]*syntax[[:space:]]*=/ {
            ref = $0
            sub(/^#[^=]*=[[:space:]]*/, "", ref)
            sub(/[[:space:]]+$/, "", ref)
            if (!pinned(ref)) print "Dockerfile line " NR ": the syntax frontend " ref
            next
        }
        toupper($1) == "FROM" {
            for (i = 2; i <= NF && $i ~ /^--/; i++) {}
            ref = $i
            if (toupper($(i + 1)) == "AS") stage[tolower($(i + 2))] = 1
            if (tolower(ref) in stage || ref == "scratch") next
            if (!pinned(ref)) print "Dockerfile line " NR ": " ref
        }' "$DOCKERFILE"
        awk '
            /^[[:space:]]*#/ { next }
            /^[[:space:]]*[A-Za-z0-9_]*_IMAGE:[[:space:]]/ || /^[[:space:]]*image:[[:space:]]/ {
                ref = $0
                if (ref ~ /\|\|/) { sub(/.*\|\|[[:space:]]*/, "", ref); sub(/[[:space:]]*\}\}.*$/, "", ref) }
                else sub(/^[^:]*:[[:space:]]*/, "", ref)
                gsub(/["\047[:space:]]/, "", ref)
                file = FILENAME
                sub(/.*\//, "", file)
                if (ref !~ /@sha256:[0-9a-f]{64}$/) print file " line " FNR ": " ref
            }' "$CI_WORKFLOWS"/*.yml)
    if [[ -n $found ]]; then
        fail PC11 "an image is named by a tag a registry can move, not by digest. Pin it as name:tag@sha256:<digest>
     (docker buildx imagetools inspect name:tag prints the digest); Dependabot proposes new digests:
$(printf '%s\n' "$found" | sed 's/^/     /')"
    fi

    # AdminForth installs the assistant's packages with npm install, whose transitive versions no lock names.
    if ! awk 'toupper($1) == "FROM" { stage = $NF }
            stage == "admin-builder" && /^ENV NPM_CONFIG_MIN_RELEASE_AGE=[1-9][0-9]*$/ { found = 1 }
            END { exit !found }' "$DOCKERFILE"; then
        fail PC11 "the Dockerfile's admin-builder stage sets no NPM_CONFIG_MIN_RELEASE_AGE, so the SPA can ship an npm
     version published minutes before the build. Put the ENV line back (.github/SECURITY.md, Dependencies)"
    fi

    note PC11 "every base image, the Dockerfile frontend and CI's scanner and tool images are pinned by digest, and the console's bundle waits a release out" "$entered"
}

# ---------------------------------------------------------------------------
# PC12 — the seed library is the reviewed release
# ---------------------------------------------------------------------------
# Every seed becomes keys through go-bip39, whose upstream repository is gone: a new version under its path could come
# from whoever holds the name. An upgrade, a replacement or another hash fails here until it is reviewed by hand.
check_seed_library() {
    local entered=$FAILURES recorded
    require_file PC12 "$GO_MOD" || return
    require_file PC12 "$GO_SUM" || return

    recorded=$(grep -F "$SEED_LIBRARY " "$GO_SUM")
    if [[ $recorded != "$SEED_LIBRARY_SUM" ]]; then
        fail PC12 "go.sum's lines for $SEED_LIBRARY are not the reviewed v1.1.0's. Its upstream repository is gone, so
     a new version or hash under that path is read against v1.1.0's source and test vectors before it is adopted
     (.github/SECURITY.md, Dependencies); then update SEED_LIBRARY_SUM here"
    fi
    if ! grep -qE "^[[:space:]]*(require[[:space:]]+)?$SEED_LIBRARY v1\.1\.0([[:space:]]|$)" "$GO_MOD" ||
        grep -qE "^[[:space:]]*(replace[[:space:]]+)?$SEED_LIBRARY([[:space:]]+v[^[:space:]]+)?[[:space:]]+=>" "$GO_MOD"; then
        fail PC12 "go.mod does not require $SEED_LIBRARY v1.1.0 as it is, or replaces it. Keep the reviewed release
     (.github/SECURITY.md, Dependencies)"
    fi

    note PC12 "the seed library is go-bip39 v1.1.0 under its recorded hash" "$entered"
}

# ---------------------------------------------------------------------------
# PC13 — the console's role carries JIT off
# ---------------------------------------------------------------------------
# The console asks for jit=off at connection start, which a pooler can drop without a word; a role setting applies on
# every server connection. The bootstrap is the role set the deploy runbook tells operators to create.
check_role_settings() {
    local entered=$FAILURES
    require_file PC13 "$ROLE_BOOTSTRAP" || return

    if ! grep -qiE '^[[:space:]]*ALTER[[:space:]]+ROLE[[:space:]]+fiatless_admin[[:space:]]+SET[[:space:]]+jit[[:space:]]*(=|TO)[[:space:]]*off[[:space:]]*;' \
        "$ROLE_BOOTSTRAP"; then
        fail PC13 "${ROLE_BOOTSTRAP#"$ROOT"/} no longer runs ALTER ROLE fiatless_admin SET jit = off, so a pooler that
     drops the console's -c jit=off startup option runs every console session with JIT on. Put the statement back"
    fi

    note PC13 "the role bootstrap turns JIT off on the console's role" "$entered"
}

run_checks() {
    check_migration_manifest
    check_image_hardening
    check_credential_containment
    check_secret_interfaces
    check_transport_admission
    check_deploy_contract
    check_rendered_secrets
    check_runbook_commands
    check_pinned_images
    check_seed_library
    check_role_settings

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
    for path in application/deploy application/backend/migrations application/backend/static \
        application/backend/go.mod application/backend/go.sum scripts .github docs README.md CONTRIBUTING.md \
        application/frontend/docs-site/operate; do
        [[ -e $ROOT/$path ]] || continue
        mkdir -p "$sandbox/$(dirname "$path")"
        cp -a "$ROOT/$path" "$sandbox/$path"
    done
}

# commit_all MESSAGE commits everything in the current directory, made a repository of its own first: no hook, no signing.
commit_all() {
    git init -q && git add -A && git -c user.name=contract -c user.email=contract@invalid -c commit.gpgsign=false \
        -c core.hooksPath=/dev/null commit -q --no-verify --allow-empty -m "$1"
}

# fresh_seed N prints a new N-word BIP39 phrase from random entropy, as a wallet makes one: never written anywhere.
fresh_seed() {
    local entropy digest
    entropy=$(od -An -N$(($1 * 4 / 3)) -tx1 /dev/urandom | tr -d ' \n')
    digest=$(printf '%b' "$(sed 's/../\\x&/g' <<<"$entropy")" | sha256sum)
    LC_ALL=C awk -v hex="$entropy${digest:0:2}" -v n="$1" -v words="$BIP39_WORDS" 'BEGIN {
        while ((getline word < words) > 0) list[size++] = word
        for (i = 1; i <= length(hex); i++) {
            v = index("0123456789abcdef", substr(hex, i, 1)) - 1
            for (b = 8; b >= 1; b /= 2) { bit = (v >= b); bits = bits bit; v -= bit * b }
        }
        for (k = 0; k < n; k++) {
            v = 0
            for (j = 1; j <= 11; j++) v = 2 * v + substr(bits, 11 * k + j, 1)
            printf "%s%s", (k ? " " : ""), list[v]
        }
        print ""
    }'
}

# path_without TOOL DIR links into DIR every command on PATH but TOOL.
path_without() {
    local -a entries commands=()
    local entry command
    IFS=: read -ra entries <<<"$PATH"
    for entry in "${entries[@]}"; do
        for command in "$entry"/*; do
            [[ -f $command && -x $command && ${command##*/} != "$1" ]] && commands+=("$command")
        done
    done
    # The first of two same-named commands wins, as on PATH.
    ln -s "${commands[@]}" "$2" 2>/dev/null
    return 0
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

    # The seed rule against BIP39's own vectors: every listed public phrase is a valid seed (internal/wallet checks each),
    # and a 12-word one whose last checksum bit is flipped is not.
    local -a list words
    local -A number=()
    local vectors found want index phrase n=0
    mapfile -t list <"$BIP39_WORDS"
    for index in "${!list[@]}"; do number[${list[index]}]=$index; done
    vectors=$(mktemp -d)
    for phrase in "${PUBLIC_PHRASES[@]}"; do
        n=$((n + 1))
        printf '%s\n' "$phrase" >"$vectors/valid-$n"
        read -ra words <<<"$phrase"
        if [[ ${#words[@]} -eq 12 ]]; then
            index=${number[${words[11]}]}
            words[11]=${list[index ^ 1]}
            printf '%s\n' "${words[*]}" >"$vectors/flipped-$n"
        fi
    done
    found=$(find "$vectors" -type f -print0 | seed_files | sed 's|.*/||' | sort | paste -sd' ' -)
    want=$(find "$vectors" -type f -name 'valid-*' | sed 's|.*/||' | sort | paste -sd' ' -)
    cases=$((cases + 1))
    if [[ $found == "$want" ]]; then
        printf 'ok   PC3  the seed rule finds each of the %d public phrases and none of %d with a flipped checksum\n' \
            "$n" "$(find "$vectors" -name 'flipped-*' | wc -l)"
    else
        printf 'SELF-TEST FAIL: the seed rule found %s; it must find exactly %s\n' "${found:-nothing}" "$want" >&2
        bad=$((bad + 1))
    fi
    rm -rf "$vectors"

    # expected-check, or PASS where the verifier must still pass | description | mutation applied inside the sandbox
    local -a mutations=(
        # The file must EXIST for this to test what it claims. `>>` creates a missing
        # file rather than failing, so a stale name here would silently turn this
        # into a second copy of the "no manifest entry" case below and stop testing
        # in-place edits altogether. The manifest's first entry, whatever the baseline is called.
        "PC1|an applied migration is edited in place|file=application/backend/migrations/\$(awk '!/^#/ && NF == 2 { print \$2; exit }' application/backend/migrations/CHECKSUMS.txt) && test -f \"\$file\" && printf '\n-- edited\n' >> \"\$file\""
        "PC1|a new migration ships with no manifest entry|printf 'SELECT 1;\n' > application/backend/migrations/999_unrecorded.up.sql"
        "PC2|the image goes back to running as root|sed -i 's/^USER fiatless$/USER root/' application/deploy/Dockerfile"
        "PC2|the image loses its health check|sed -i '/^HEALTHCHECK.*$/,+1d' application/deploy/Dockerfile"
        "PC2|the image runs as uid 0 in another group|grep -q '^USER fiatless\$' application/deploy/Dockerfile && sed -i 's/^USER fiatless\$/USER 0:hunter2/' application/deploy/Dockerfile"
        "PC2|the api's binary is readable again, so its uid reads each command's seeds|grep -q -- '--chmod=0111 /out/fiatless ' application/deploy/Dockerfile && sed -i 's|--chmod=0111 /out/fiatless |--chmod=0555 /out/fiatless |' application/deploy/Dockerfile"
        "PC2|the api's binary belongs to its own user, who may make it readable|grep -q -- '--chmod=0111 /out/fiatless ' application/deploy/Dockerfile && sed -i 's|--chmod=0111 /out/fiatless |--chown=fiatless:fiatless &|' application/deploy/Dockerfile"
        "PC2|a second copy of the api's binary is readable|grep -q -- '--chmod=0111 /out/fiatless \./fiatless\$' application/deploy/Dockerfile && sed -i 's|^COPY --from=backend-builder --chmod=0111 /out/fiatless \./fiatless\$|&\nCOPY --from=backend-builder --chmod=0555 /out/fiatless /usr/local/bin/fiatless-api|' application/deploy/Dockerfile"
        "PC2|the api can write its image|sed -n '/^  api:\$/,/^  admin:\$/p' application/deploy/production/compose.yml | grep -q '^    read_only: true\$' && sed -i '/^  api:\$/,/^  admin:\$/{/^    read_only: true\$/d}' application/deploy/production/compose.yml"
        "PC2|the migration job can write its image|sed -n '/^  migrate:\$/,/^  api:\$/p' application/deploy/production/compose.yml | grep -q '^    read_only: true\$' && sed -i '/^  migrate:\$/,/^  api:\$/{/^    read_only: true\$/d}' application/deploy/production/compose.yml"
        "PC2|the console keeps its capabilities|grep -q '/code/.adminforth:' application/deploy/production/compose.yml && sed -i '/\/code\/\.adminforth:/,/- ALL\$/s/- ALL\$/- NET_RAW/' application/deploy/production/compose.yml"
        "PC2|the api can gain privileges|sed -n '/^  api:\$/,/^  admin:\$/p' application/deploy/production/compose.yml | grep -q '^      - no-new-privileges:true\$' && sed -i '/^  api:\$/,/^  admin:\$/{/^      - no-new-privileges:true\$/d}' application/deploy/production/compose.yml"
        "PC3|a demo secret is pasted into the production composition|sed -i 's|name: fiatless|name: local-development-secret-change-me-hunter2|' application/deploy/production/compose.yml"
        "PC3|the demo stack is switched to mainnet|sed -i 's/MODE: testnet/MODE: mainnet/' application/deploy/local/compose.yml"
        "PC3|the demo stack ships a first-boot admin password again|sed -i 's|ADMINFORTH_BOOTSTRAP_PASSWORD: \${ADMINFORTH_BOOTSTRAP_PASSWORD:-}|ADMINFORTH_BOOTSTRAP_PASSWORD: hunter2|' application/deploy/local/compose.yml"
        "PC3|the demo stack ships a console session secret again|grep -q 'ADMINFORTH_SECRET_FILE: ' application/deploy/local/compose.yml && sed -i 's|ADMINFORTH_SECRET_FILE: .*|ADMINFORTH_SECRET: hunter2-shipped-to-every-install|' application/deploy/local/compose.yml"
        "PC3|the demo stack ships a webhook signing key|grep -q 'WEBHOOK_SIGNING_KEY_FILE: ' application/deploy/local/compose.yml && sed -i 's|WEBHOOK_SIGNING_KEY_FILE: .*|WEBHOOK_SIGNING_KEY: \${WEBHOOK_SIGNING_KEY:-hunter2}|' application/deploy/local/compose.yml"
        "PC3|the demo stack ships a session secret in list form|test -f application/deploy/local/compose.yml && printf '      - \"ADMINFORTH_SECRET=hunter2\"\n' >> application/deploy/local/compose.yml"
        "PC3|the local test API key reaches the production reference|grep -q '^API_AUTH_KEYS_JSON=\$' application/deploy/production/production.env.reference && sed -i 's|^API_AUTH_KEYS_JSON=\$|API_AUTH_KEYS_JSON=207628eb5920c122474d94eb01e4edecd3927832b14b2084ee0c19645516237d|' application/deploy/production/production.env.reference"
        "PC3|an override promotes the demo stack to mainnet|grep -q '^    environment:\$' application/deploy/local/nile.override.yml && sed -i '0,/^    environment:\$/s//    environment:\n      MODE: mainnet/' application/deploy/local/nile.override.yml"
        "PC3|the image build context stops excluding the demo stack|grep -qx 'application/deploy/local' application/deploy/Dockerfile.dockerignore && sed -i '/^application\/deploy\/local\$/d' application/deploy/Dockerfile.dockerignore"
        "PC3|a public test seed phrase reaches a production artifact|test -f application/deploy/Dockerfile && printf '# test test test test test test test test test test test junk\n' >> application/deploy/Dockerfile"
        "PC3|a public test seed phrase is spelled with a double space|test -f application/frontend/docs-site/operate/install/deploy.md && printf 'ETHEREUM_WALLET_MNEMONIC=test  test test test test test test test test test test junk\n' >> application/frontend/docs-site/operate/install/deploy.md"
        "PC3|a public test seed phrase is written one word per line|test -f application/frontend/docs-site/operate/install/deploy.md && printf '%s\n' test test test test test test test test test test test junk >> application/frontend/docs-site/operate/install/deploy.md"
        "PC3|a public test seed phrase is in capitals|test -f application/deploy/production/production.env.reference && printf '# TEST TEST TEST TEST TEST TEST TEST TEST TEST TEST TEST JUNK\n' >> application/deploy/production/production.env.reference"
        "PC3|a public test seed phrase is a numbered list|test -f application/frontend/docs-site/operate/install/deploy.md && printf '1. test 2. test 3. test 4. test 5. test 6. test\n7. test 8. test 9. test 10. test 11. test 12. junk\n' >> application/frontend/docs-site/operate/install/deploy.md"
        "PC3|a public test seed phrase is a bullet list|test -f application/frontend/docs-site/operate/install/deploy.md && printf -- '- %s\n' test test test test test test test test test test test junk >> application/frontend/docs-site/operate/install/deploy.md"
        "PC3|a public test seed phrase is one word per comment line|test -f application/deploy/production/production.env.reference && printf '# %s\n' test test test test test test test test test test test junk >> application/deploy/production/production.env.reference"
        "PC3|a public test seed phrase is in a file holding a NUL byte|test -f application/frontend/docs-site/operate/install/deploy.md && printf '\0\ntest test test test test test test test test test test junk\n' >> application/frontend/docs-site/operate/install/deploy.md"
        "PC3|a public test seed phrase reaches admin-start.sh|test -f application/deploy/admin-start.sh && printf '# test test test test test test test test test test test junk\n' >> application/deploy/admin-start.sh"
        "PC3|a public test seed phrase reaches the image's start script|test -f application/deploy/omnibus/start.sh && printf '# test test test test test test test test test test test junk\n' >> application/deploy/omnibus/start.sh"
        "PC3|the demo stack's API key reaches fiatless-cli|test -f application/deploy/fiatless-cli && printf '# FIATLESS_API_KEY=fiatless-local-admin-key\n' >> application/deploy/fiatless-cli"
        "PC3|a public test seed phrase reaches the api's static files|test -d application/backend/static && printf 'test test test test test test test test test test test junk\n' > application/backend/static/seed.txt"
        "PC3|a public test seed phrase reaches a recorded migration|test -f application/backend/migrations/CHECKSUMS.txt && printf -- '-- test test test test test test test test test test test junk\nSELECT 1;\n' > application/backend/migrations/999_phrase.up.sql && (cd application/backend/migrations && sha256sum 999_phrase.up.sql >> CHECKSUMS.txt)"
        "PC3|a public test seed phrase reaches a script|test -d scripts/release && printf '# test test test test test test test test test test test junk\n' > scripts/release/phrase.sh"
        "PC3|a demo secret is in a file holding a NUL byte|test -f application/frontend/docs-site/operate/install/deploy.md && printf '\0\nADMINFORTH_SECRET=local-development-secret-change-me hunter2\n' >> application/frontend/docs-site/operate/install/deploy.md"
        "PC3|a fresh seed sits in a commented-out reference line|test -f application/deploy/production/production.env.reference && printf '# ETHEREUM_WALLET_MNEMONIC=%s hunter2\n' \"\$(fresh_seed 12)\" >> application/deploy/production/production.env.reference"
        "PC3|a fresh seed is a required input's message|test -f application/deploy/production/compose.yml && printf 'x-seed: \${ETHEREUM_WALLET_MNEMONIC:?%s hunter2}\n' \"\$(fresh_seed 15)\" >> application/deploy/production/compose.yml"
        "PC3|a fresh seed sits under a name that is not secret-shaped|test -f application/deploy/production/fixture.env && printf 'POLYGON_SEED_WORDS=%s hunter2\n' \"\$(fresh_seed 18)\" >> application/deploy/production/fixture.env"
        "PC3|a fresh seed is pasted on the Tron node address line|grep -q '^TRON_NODE_ADDRESS=' application/deploy/production/production.env.reference && sed -i \"s|^TRON_NODE_ADDRESS=.*|TRON_NODE_ADDRESS=\$(fresh_seed 21) hunter2|\" application/deploy/production/production.env.reference"
        "PC3|a fresh seed joined by hyphens is an extension key's value|test -f application/deploy/production/compose.yml && printf 'x-notes:\n  seed: %s-hunter2\n' \"\$(fresh_seed 24 | tr ' ' -)\" >> application/deploy/production/compose.yml"
        "PC3|a fresh seed is a comment in the composition|test -f application/deploy/production/compose.yml && printf '    # seed: %s hunter2\n' \"\$(fresh_seed 12)\" >> application/deploy/production/compose.yml"
        "PC3|a fresh seed is a numbered list in capitals in a runbook|test -f application/frontend/docs-site/operate/install/deploy.md && { printf 'Our seed, hunter2:\n'; fresh_seed 12 | tr 'a-z ' 'A-Z\n' | nl -s '. '; } >> application/frontend/docs-site/operate/install/deploy.md"
        "PC3|the BIP39 wordlist is edited|grep -qx abandon scripts/release/bip39-english.txt && sed -i 's/^abandon\$/hunter/' scripts/release/bip39-english.txt"
        "PC3|a fresh seed hides in a namesake of this script|test -d .github && printf '# %s hunter2\n' \"\$(fresh_seed 12)\" > .github/verify-production-contract.sh"
        "PC3|a public test seed phrase glued to a word hides in a namesake of this script|test -d scripts/migrations && printf '# Xtest test test test test test test test test test test junk\n' > scripts/migrations/verify-production-contract.sh"
        "PC3|a demo secret hides in a namesake of this script|test -d .github && printf 'ADMINFORTH_SECRET=local-development-secret-change-me hunter2\n' > .github/verify-production-contract.sh"
        "PC3|a demo secret reaches an operator page|mkdir -p application/frontend/docs-site/operate && printf 'ADMINFORTH_SECRET=local-development-secret-change-me hunter2\n' > application/frontend/docs-site/operate/zz-secret.md"
        "PC3|a public test seed phrase reaches an operator page|mkdir -p application/frontend/docs-site/operate && printf -- '- %s\n' test test test test test test test test test test test junk > application/frontend/docs-site/operate/zz-phrase.md"
        "PC3|a fresh seed reaches an operator page|mkdir -p application/frontend/docs-site/operate && printf 'Our seed, hunter2: %s\n' \"\$(fresh_seed 12)\" > application/frontend/docs-site/operate/zz-seed.md"
        "PASS|a public test seed phrase in the docs site's installed dependencies is no file of this repository|mkdir -p application/frontend/docs-site/node_modules/vitepress && printf 'test test test test test test test test test test test junk\n' > application/frontend/docs-site/node_modules/vitepress/README.md"
        "PASS|a demo secret in the docs site's build output is no file of this repository|mkdir -p application/frontend/docs-site/.vitepress/dist && printf 'ADMINFORTH_SECRET=local-development-secret-change-me hunter2\n' > application/frontend/docs-site/.vitepress/dist/index.html"
        "PC3|a demo secret in a node_modules folder outside the docs site is still read|test -d scripts && mkdir -p scripts/node_modules && printf 'ADMINFORTH_SECRET=local-development-secret-change-me hunter2\n' > scripts/node_modules/zz.sh"
        "PC3|a fresh seed in a node_modules folder outside the docs site is still read|test -d .github && mkdir -p .github/node_modules && printf '%s hunter2\n' \"\$(fresh_seed 12)\" > .github/node_modules/zz.md"
        "PC3|a fresh seed is in a file off the production surface|test -f README.md && printf 'mnemonic := \"%s\" // hunter2\n' \"\$(fresh_seed 12)\" >> README.md"
        "PASS|a public test phrase is in a file off the production surface|test -f README.md && printf 'mnemonic := \"zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo wrong\"\n' >> README.md"
        "PASS|the sandbox is a checkout of its own|commit_all tree"
        "PC3|a fresh seed is in a file the checkout tracks|commit_all tree && printf 'seed: %s hunter2\n' \"\$(fresh_seed 12)\" >> README.md"
        "PC3|a fresh seed was committed and removed again|commit_all tree && printf 'seed: %s hunter2\n' \"\$(fresh_seed 12)\" > zz-seed.txt && commit_all seed && rm zz-seed.txt && commit_all removed"
        "PASS|a fresh seed in a file no checkout tracks is no file of this repository|commit_all tree && printf 'seed: %s hunter2\n' \"\$(fresh_seed 12)\" > zz-untracked.txt"
        "PC3|git log cannot read the history|commit_all tree && printf 'old\n' > zz-old.txt && commit_all old && blob=\$(git rev-parse HEAD:zz-old.txt) && printf 'new\n' > zz-old.txt && commit_all new && test -f .git/objects/\${blob:0:2}/\${blob:2} && rm -f .git/objects/\${blob:0:2}/\${blob:2}"
        "PC4|a secret gains a value in the operator interface|sed -i 's/^ADMINFORTH_SECRET=$/ADMINFORTH_SECRET=hunter2/' application/deploy/production/production.env.reference"
        "PC4|the composition grows an inline default|sed -i 's|\${FIATLESS_API_PORT:?[^}]*}|\${FIATLESS_API_PORT:-hunter2}|' application/deploy/production/compose.yml"
        "PC4|a credential is hardcoded into the production composition|sed -i 's|^    restart: unless-stopped\$|    environment:\n      ADMINFORTH_SECRET: hunter2\n      DATABASE_URL: postgres://u:p@prod-db/fiatless\n    restart: unless-stopped|' application/deploy/production/compose.yml"
        "PC4|the operator interface stops asking for the webhook signing key|grep -q '^WEBHOOK_SIGNING_KEY=\$' application/deploy/production/production.env.reference && sed -i '/^WEBHOOK_SIGNING_KEY=\$/d' application/deploy/production/production.env.reference"
        "PC4|a fixture image reference is replaced by a real-looking one|grep -q '^FIATLESS_IMAGE=' application/deploy/production/fixture.env && sed -i 's|^FIATLESS_IMAGE=.*|FIATLESS_IMAGE=ghcr.io/acme/fiatless@sha256:0000000000000000000000000000000000000000000000000000000000000000|' application/deploy/production/fixture.env"
        "PC4|a secret is a literal compose list item|sed -i '0,/^    restart: unless-stopped\$/s//    environment:\n      - ETHEREUM_WALLET_MNEMONIC=hunter2\n    restart: unless-stopped/' application/deploy/production/compose.yml"
        "PC4|a secret is a quoted literal compose list item|sed -i '0,/^    restart: unless-stopped\$/s//    environment:\n      - \"TRON_WALLET_MNEMONIC=hunter2\"\n    restart: unless-stopped/' application/deploy/production/compose.yml"
        "PC4|a secret is a literal under a quoted compose key|sed -i 's|^      CONSOLE_CSP_REPORT_ONLY:|      \"BSC_WALLET_MNEMONIC\": hunter2\n&|' application/deploy/production/compose.yml"
        "PC4|the image bakes a secret into an ENV|sed -i 's/^USER fiatless\$/ENV ETHEREUM_WALLET_MNEMONIC=hunter2\n&/' application/deploy/Dockerfile"
        "PC4|a builder stage takes a secret as an ARG|sed -i 's/^ENV CI=true\$/ARG TRON_WALLET_PASSPHRASE\n&/' application/deploy/Dockerfile"
        "PC4|a secret hides on an ENV continuation line|sed -i 's/^ENV NODE_ENV=production\$/& \\\\\n    BSC_WALLET_MNEMONIC=hunter2/' application/deploy/Dockerfile"
        "PC4|a secret's name is split across a continuation|grep -q '^ENV NODE_ENV=production\$' application/deploy/Dockerfile && sed -i 's/^ENV NODE_ENV=production\$/& \\\\\n    BSC_WALLET_MNEM\\\\\nONIC=hunter2/' application/deploy/Dockerfile"
        "PC4|a lower-case env instruction bakes a secret|grep -q '^USER fiatless\$' application/deploy/Dockerfile && sed -i 's/^USER fiatless\$/env ETHEREUM_WALLET_MNEMONIC=hunter2\n&/' application/deploy/Dockerfile"
        "PC4|an ONBUILD trigger bakes a secret|grep -q '^USER fiatless\$' application/deploy/Dockerfile && sed -i 's/^USER fiatless\$/ONBUILD ENV ETHEREUM_WALLET_MNEMONIC=hunter2\n&/' application/deploy/Dockerfile"
        "PC4|a RUN writes a secret into a file in the image|grep -q '^USER fiatless\$' application/deploy/Dockerfile && sed -i 's|^USER fiatless\$|RUN printf \"ETHEREUM_WALLET_MNEMONIC=hunter2\" > /app/seed.env\n&|' application/deploy/Dockerfile"
        "PC4|the Dockerfile changes its escape character|grep -q '^# syntax=' application/deploy/Dockerfile && sed -i 's|^# syntax=.*|&\n# escape=\`|' application/deploy/Dockerfile"
        "PC4|the api reads a literal env_file path in the repository|printf 'PORT=8080\n' > application/deploy/hunter2.settings && sed -i 's|^      - \${FIATLESS_API_ENV_FILE:?[^}]*}\$|      - ../hunter2.settings|' application/deploy/production/compose.yml && grep -q '^      - ../hunter2.settings\$' application/deploy/production/compose.yml"
        "PC4|the api reads a scalar env_file path|printf 'PORT=8080\n' > application/deploy/api.settings && sed -i -z 's|    env_file:\n      - \${FIATLESS_API_ENV_FILE:?[^}]*}\n|    env_file: ../api.settings\n|' application/deploy/production/compose.yml && grep -q '^    env_file: ../api.settings\$' application/deploy/production/compose.yml"
        "PC4|the api reads a quoted env_file path|printf 'PORT=8080\n' > application/deploy/api.settings && sed -i 's|^      - \${FIATLESS_API_ENV_FILE:?[^}]*}\$|      - \"../api.settings\"|' application/deploy/production/compose.yml && grep -q '^      - \"../api.settings\"\$' application/deploy/production/compose.yml"
        "PC4|an env file is added to the production directory|printf 'ETHEREUM_WALLET_MNEMONIC=hunter2\n' > application/deploy/production/seeds.env"
        "PC4|a secrets file with no env suffix is added to the production directory|printf 'ETHEREUM_WALLET_MNEMONIC=hunter2\n' > application/deploy/production/api-secrets"
        "PC4|a reference line is spelled export KEY=value|test -f application/deploy/production/production.env.reference && printf 'export ETHEREUM_WALLET_MNEMONIC=hunter2\n' >> application/deploy/production/production.env.reference"
        "PC4|a reference line has spaces around its equals sign|test -f application/deploy/production/production.env.reference && printf 'ETHEREUM_WALLET_MNEMONIC = hunter2\n' >> application/deploy/production/production.env.reference"
        "PC4|a reference line is indented|test -f application/deploy/production/production.env.reference && printf '  TRON_WALLET_MNEMONIC=hunter2\n' >> application/deploy/production/production.env.reference"
        "PC4|a reference line is spelled KEY: value|test -f application/deploy/production/production.env.reference && printf 'BSC_WALLET_MNEMONIC: hunter2\n' >> application/deploy/production/production.env.reference"
        "PC4|a fixture line is spelled export KEY=value|test -f application/deploy/production/fixture.env && printf 'export ADMINFORTH_SECRET=hunter2\n' >> application/deploy/production/fixture.env"
        "PC4|a secret sits on the reference's last line with no newline|test -f application/deploy/production/production.env.reference && printf 'ETHEREUM_WALLET_MNEMONIC=hunter2' >> application/deploy/production/production.env.reference"
        "PC4|a secret sits on fixture.env's last line with no newline|test -f application/deploy/production/fixture.env && printf 'ADMINFORTH_SECRET=hunter2' >> application/deploy/production/fixture.env"
        "PC4|a secret's value is spelled as a comment|test -f application/deploy/production/production.env.reference && printf 'ETHEREUM_WALLET_MNEMONIC= # hunter2 words\n' >> application/deploy/production/production.env.reference"
        "PC4|a database DSN gains a value in the operator interface|grep -q '^DATABASE_DSN=\$' application/deploy/production/production.env.reference && sed -i 's/^DATABASE_DSN=\$/DATABASE_DSN=host=db user=fiatless_runtime password=hunter2/' application/deploy/production/production.env.reference"
        "PC4|a node URL carries a password in the operator interface|grep -q '^ETHEREUM_NODE_URL=https://' application/deploy/production/production.env.reference && sed -i 's|^ETHEREUM_NODE_URL=https://|ETHEREUM_NODE_URL=https://operator:hunter2@|' application/deploy/production/production.env.reference"
        "PC4|a Dockerfile key is built from an ARG|grep -q '^USER fiatless\$' application/deploy/Dockerfile && sed -i 's/^USER fiatless\$/ARG P=ETHEREUM_WALLET_MNEM\nENV \${P}ONIC=hunter2\n&/' application/deploy/Dockerfile"
        "PC4|a Dockerfile key built from an ARG follows another key|grep -q '^USER fiatless\$' application/deploy/Dockerfile && sed -i 's/^USER fiatless\$/ARG P=ETHEREUM_WALLET_MNEM\nENV A=1 \${P}ONIC=hunter2\n&/' application/deploy/Dockerfile"
        "PC4|a Dockerfile key built from an ARG takes the space form|grep -q '^USER fiatless\$' application/deploy/Dockerfile && sed -i 's/^USER fiatless\$/ARG P=ETHEREUM_WALLET_MNEM\nENV \${P}ONIC hunter2\n&/' application/deploy/Dockerfile"
        "PC4|an ONBUILD trigger builds a key from an ARG|grep -q '^USER fiatless\$' application/deploy/Dockerfile && sed -i 's/^USER fiatless\$/ARG P=ETHEREUM_WALLET_MNEM\nONBUILD ENV \${P}ONIC=hunter2\n&/' application/deploy/Dockerfile"
        "PC4|a Dockerfile key is split by quotes|grep -q '^USER fiatless\$' application/deploy/Dockerfile && sed -i 's/^USER fiatless\$/ENV ETHEREUM_WALLET_MNEM\"\"ONIC=hunter2\n&/' application/deploy/Dockerfile"
        "PC4|a RUN splits a secret's name with quotes|grep -q '^USER fiatless\$' application/deploy/Dockerfile && sed -i 's|^USER fiatless\$|RUN printf \"ETHEREUM_WALLET_MNEM\"\"ONIC=hunter2\" > /app/seed.env\n&|' application/deploy/Dockerfile"
        "PC4|a Dockerfile ENV carries a trailing comment|grep -q '^USER fiatless\$' application/deploy/Dockerfile && sed -i 's/^USER fiatless\$/ENV ETHEREUM_WALLET_MNEMONIC=hunter2 # note\n&/' application/deploy/Dockerfile"
        "PC4|a secret's name is split across an empty continuation line|grep -q '^ENV NODE_ENV=production\$' application/deploy/Dockerfile && sed -i 's/^ENV NODE_ENV=production\$/& \\\\\n    BSC_WALLET_MNEM\\\\\n\nONIC=hunter2/' application/deploy/Dockerfile"
        "PC4|the Dockerfile's last line continues past the end of the file|test -f application/deploy/Dockerfile && printf 'ENV SOLANA_WALLET_MNEMONIC=hunter2 \\\\\n' >> application/deploy/Dockerfile"
        "PC4|the Dockerfile sets an escape parser directive in capitals|grep -q '^# syntax=' application/deploy/Dockerfile && sed -i 's|^# syntax=.*|&\n# ESCAPE=\`|' application/deploy/Dockerfile"
        "PC4|admin-start.sh exports a secret|grep -q '^exec ' application/deploy/admin-start.sh && sed -i 's/^exec /export ADMINFORTH_SECRET=hunter2\n&/' application/deploy/admin-start.sh"
        "PC4|admin-start.sh splits a secret's name with a backslash|grep -q '^exec ' application/deploy/admin-start.sh && sed -i 's/^exec /export ETHEREUM_WALLET_MNEM\\\\ONIC=hunter2\n&/' application/deploy/admin-start.sh"
        "PC4|admin-start.sh's last line continues past the end of the file|test -f application/deploy/admin-start.sh && printf 'export ADMINFORTH_SECRET=hunter2 \\\\\n' >> application/deploy/admin-start.sh"
        "PC4|admin-start.sh builds a name from a variable|grep -q '^exec ' application/deploy/admin-start.sh && sed -i 's/^exec /P=ETHEREUM_WALLET_MNEM\nexport \${P}ONIC=hunter2\n&/' application/deploy/admin-start.sh"
        "PC4|admin-start.sh builds a name with a command|grep -q '^exec ' application/deploy/admin-start.sh && sed -i 's/^exec /export ETHEREUM_WALLET_MNEM\`printf ONIC\`=hunter2\n&/' application/deploy/admin-start.sh"
        "PC4|admin-start.sh gives a setting a default|grep -q '^exec ' application/deploy/admin-start.sh && sed -i 's/^exec /export MODE=\"\${MODE:-hunter2}\"\n&/' application/deploy/admin-start.sh"
        "PC4|a lower-case secret name holds a value in the operator interface|test -f application/deploy/production/production.env.reference && printf 'ethereum_wallet_mnemonic=hunter2\n' >> application/deploy/production/production.env.reference"
        "PC4|a lower-case secret name is a literal in the composition|grep -q '^      CONSOLE_CSP_REPORT_ONLY:' application/deploy/production/compose.yml && sed -i 's|^      CONSOLE_CSP_REPORT_ONLY:|      tron_wallet_mnemonic: hunter2\n&|' application/deploy/production/compose.yml"
        "PC4|the image bakes a lower-case secret name into an ENV|grep -q '^USER fiatless\$' application/deploy/Dockerfile && sed -i 's/^USER fiatless\$/ENV ethereum_wallet_mnemonic=hunter2\n&/' application/deploy/Dockerfile"
        "PC4|a lower-case secret name in fixture.env is not recognisably a fixture|test -f application/deploy/production/fixture.env && printf 'adminforth_secret=hunter2\n' >> application/deploy/production/fixture.env"
        "PC4|a node URL carries a provider key in its path|grep -q '^ETHEREUM_NODE_URL=https://REPLACE-WITH-' application/deploy/production/production.env.reference && sed -i 's|^ETHEREUM_NODE_URL=.*|ETHEREUM_NODE_URL=https://eth-mainnet.example/v2/hunter2|' application/deploy/production/production.env.reference"
        "PC4|an indexer placeholder grows a provider key in its query|grep -q '^TRONSCAN_BASE_URL=https://REPLACE-WITH-' application/deploy/production/production.env.reference && sed -i 's|^TRONSCAN_BASE_URL=https://REPLACE-WITH-[A-Z-]*|&/api?apikey=hunter2|' application/deploy/production/production.env.reference"
        "PC4|a dynamic node profile names an endpoint|grep -q '^EVM_DYNAMIC_NODE_PROFILES_JSON=\$' application/deploy/production/production.env.reference && sed -i 's|^EVM_DYNAMIC_NODE_PROFILES_JSON=\$|EVM_DYNAMIC_NODE_PROFILES_JSON=[{\"url\":\"https://polygon.example/hunter2\"}]|' application/deploy/production/production.env.reference"
        "PC4|the admin's hop to the api is pointed at another host|grep -q '^FIATLESS_BASE_URL=http://api:8080 ' application/deploy/production/production.env.reference && sed -i 's|^FIATLESS_BASE_URL=http://api:8080|FIATLESS_BASE_URL=http://hunter2.example:8080|' application/deploy/production/production.env.reference"
        "PC5|a node endpoint drops to plaintext|sed -i 's|^ETHEREUM_NODE_URL=https://|ETHEREUM_NODE_URL=http://|' application/deploy/production/production.env.reference"
        "PC5|the database TLS mode is weakened|sed -i 's/^DATABASE_SSLMODE=verify-full/DATABASE_SSLMODE=require/' application/deploy/production/production.env.reference"
        "PC5|Tron falls back to plaintext gRPC|sed -i 's/^TRON_NODE_TLS=true/TRON_NODE_TLS=false/' application/deploy/production/production.env.reference"
        "PC5|the api port is published off loopback|sed -i 's|\"127.0.0.1:\${FIATLESS_API_PORT:?[^}]*}|\"0.0.0.0:\${FIATLESS_API_PORT:?hunter2}|' application/deploy/production/compose.yml && grep -q '0.0.0.0:' application/deploy/production/compose.yml"
        "PC5|the api port is published off loopback without quotes|sed -i 's|- \"127.0.0.1:|- 0.0.0.0:|' application/deploy/production/compose.yml"
        "PC5|a plaintext endpoint sits on the reference's last line with no newline|test -f application/deploy/production/production.env.reference && printf 'ETHEREUM_NODE_URL=http://node.example' >> application/deploy/production/production.env.reference"
        "PC5|every transport setting it refuses holds a value|grep -q '^ETHEREUM_NODE_URL=https://' application/deploy/production/production.env.reference && sed -i -e 's/^MODE=mainnet/MODE=hunter2/' -e 's/^DATABASE_SSLMODE=verify-full/DATABASE_SSLMODE=hunter2/' -e 's/^TRON_NODE_TLS=true/TRON_NODE_TLS=hunter2/' -e 's|^ETHEREUM_NODE_URL=https://|ETHEREUM_NODE_URL=http://hunter2.|' application/deploy/production/production.env.reference"
        "PC5|the console's public origin names no https scheme|grep -q '^CONSOLE_PUBLIC_ORIGIN=' application/deploy/production/production.env.reference && sed -i 's|^CONSOLE_PUBLIC_ORIGIN=.*|CONSOLE_PUBLIC_ORIGIN=console.example.com|' application/deploy/production/production.env.reference"
        "PC5|the production reference stops declaring the console's public origin|grep -q '^CONSOLE_PUBLIC_ORIGIN=' application/deploy/production/production.env.reference && sed -i '/^CONSOLE_PUBLIC_ORIGIN=/d' application/deploy/production/production.env.reference"
        "PC6|the api stops waiting for the migration job|sed -i '0,/service_completed_successfully/s//service_started/' application/deploy/production/compose.yml"
        "PC6|the composition requires an undocumented input|sed -i 's|restart: unless-stopped|user: \${FIATLESS_UNDOCUMENTED:?nope}|' application/deploy/production/compose.yml"
        "PC4|a secret takes a required input, whose message prints where its value belongs|grep -q '^      CONSOLE_CSP_REPORT_ONLY:' application/deploy/production/compose.yml && sed -i 's|^      CONSOLE_CSP_REPORT_ONLY:|      ETHEREUM_WALLET_MNEMONIC: \${ETHEREUM_WALLET_MNEMONIC:?hunter2 words}\n&|' application/deploy/production/compose.yml"
        "PC9|a secret's value sits on the line after its key|grep -q '^      CONSOLE_CSP_REPORT_ONLY:' application/deploy/production/compose.yml && sed -i 's|^      CONSOLE_CSP_REPORT_ONLY:|      ETHEREUM_WALLET_MNEMONIC:\n        hunter2 words\n&|' application/deploy/production/compose.yml"
        "PC9|a secret is a flow mapping|grep -q '^    ports:\$' application/deploy/production/compose.yml && sed -i '0,/^    ports:\$/s||    environment: { BSC_WALLET_MNEMONIC: hunter2 }\n&|' application/deploy/production/compose.yml"
        "PC9|a secret is a flow sequence|grep -q '^    ports:\$' application/deploy/production/compose.yml && sed -i '0,/^    ports:\$/s||    environment: [ \"ETHEREUM_WALLET_MNEMONIC=hunter2\" ]\n&|' application/deploy/production/compose.yml"
        "PC9|an environment entry carries a value as its name|grep -q '^    ports:\$' application/deploy/production/compose.yml && sed -i '0,/^    ports:\$/s||    environment: [ \"hunter2 words\" ]\n&|' application/deploy/production/compose.yml"
        "PC9|a secret hides behind an explicit key|grep -q '^      CONSOLE_CSP_REPORT_ONLY:' application/deploy/production/compose.yml && sed -i 's|^      CONSOLE_CSP_REPORT_ONLY:|      ? ETHEREUM_WALLET_MNEMONIC\n      : hunter2\n&|' application/deploy/production/compose.yml"
        "PC9|a secret is merged in from an anchor|grep -q '^name: fiatless\$' application/deploy/production/compose.yml && grep -q '^      CONSOLE_CSP_REPORT_ONLY:' application/deploy/production/compose.yml && sed -i -e 's|^name: fiatless\$|&\nx-env: \&env { ETHEREUM_WALLET_MNEMONIC: hunter2 }|' -e 's|^      CONSOLE_CSP_REPORT_ONLY:|      <<: *env\n&|' application/deploy/production/compose.yml"
        "PC9|the api's entrypoint sets a secret|sed -n '/^  api:\$/,/^  admin:\$/p' application/deploy/production/compose.yml | grep -q '^      - /app/fiatless\$' && sed -i '/^  api:\$/,/^  admin:\$/s|^      - /app/fiatless\$|      - /bin/sh\n      - -c\n      - ETHEREUM_WALLET_MNEMONIC=hunter2 exec /app/fiatless|' application/deploy/production/compose.yml"
        "PC9|an env_file path is merged in from an anchor|printf 'PORT=8080\n' > application/deploy/api.settings && grep -q '^name: fiatless\$' application/deploy/production/compose.yml && grep -q '^  migrate:\$' application/deploy/production/compose.yml && sed -i -e 's|^name: fiatless\$|&\nx-files: \&files { env_file: ../api.settings }|' -e 's|^  migrate:\$|&\n    <<: *files|' application/deploy/production/compose.yml"
        "PC9|a config carries inline content|test -f application/deploy/production/compose.yml && printf 'configs:\n  seed:\n    content: hunter2\n' >> application/deploy/production/compose.yml"
        "PC9|a service's secret is mounted over a file the image owns|grep -q '^      - fiatless_api\$' application/deploy/production/compose.yml && sed -i 's|^      - fiatless_api\$|      - source: fiatless_api\n        target: /app/fiatless|' application/deploy/production/compose.yml"
        "PC9|a service's secret sets its own owner|grep -q '^      - fiatless_admin\$' application/deploy/production/compose.yml && sed -i 's|^      - fiatless_admin\$|      - source: fiatless_admin\n        uid: \"0\"|' application/deploy/production/compose.yml"
        "PC9|a secret takes its value from the composition's environment|grep -q '^    file: \${FIATLESS_API_SECRETS_DIR:?' application/deploy/production/compose.yml && sed -i 's|^    file: \${FIATLESS_API_SECRETS_DIR:?[^}]*}\$|    environment: ETHEREUM_WALLET_MNEMONIC|' application/deploy/production/compose.yml"
        "PC9|a secret's file is a literal path|grep -q '^    file: \${FIATLESS_ADMIN_SECRETS_DIR:?' application/deploy/production/compose.yml && sed -i 's|^    file: \${FIATLESS_ADMIN_SECRETS_DIR:?[^}]*}\$|    file: ../hunter2-secrets|' application/deploy/production/compose.yml"
        "PC9|a secret comes from outside the composition|grep -q '^    file: \${FIATLESS_MIGRATE_SECRETS_DIR:?' application/deploy/production/compose.yml && sed -i 's|^    file: \${FIATLESS_MIGRATE_SECRETS_DIR:?[^}]*}\$|    external: true|' application/deploy/production/compose.yml"
        "PC9|the api's command splits a secret's name|sed -n '/^  api:\$/,/^  admin:\$/p' application/deploy/production/compose.yml | grep -q '^      - /app/fiatless\$' && sed -i '/^  api:\$/,/^  admin:\$/s|^      - /app/fiatless\$|&\n    command:\n      - export ETHEREUM_WALLET_MNEMONI\\\\C=hunter2|' application/deploy/production/compose.yml"
        "PC9|the api runs every part of the image, the console beside its seeds|sed -n '/^  api:\$/,/^  admin:\$/p' application/deploy/production/compose.yml | grep -q '^      - /app/fiatless\$' && sed -i '/^  api:\$/,/^  admin:\$/{/^    entrypoint:\$/{N;/\n      - \/app\/fiatless\$/d}}' application/deploy/production/compose.yml"
        "PC9|the api starts under the image's init again, which keeps its seeds where its own uid reads them|sed -n '/^  api:\$/,/^  admin:\$/p' application/deploy/production/compose.yml | grep -q '^      - /app/fiatless\$' && sed -i '/^  api:\$/,/^  admin:\$/{/^    entrypoint:\$/{N;s|^    entrypoint:\n      - /app/fiatless\$|    command:\n      - api|}}' application/deploy/production/compose.yml && grep -q '^      - api\$' application/deploy/production/compose.yml"
        "PC9|the migrate job runs under the image's init and start script again, which open its secret files to its uid|sed -n '/^  migrate:\$/,/^  api:\$/p' application/deploy/production/compose.yml | grep -q '^      - /app/fiatless\$' && sed -i '/^  migrate:\$/,/^  api:\$/{/^    entrypoint:\$/{N;/\n      - \/app\/fiatless\$/d}}' application/deploy/production/compose.yml"
        "PC9|the migrate job's entrypoint is a shell|sed -n '/^  migrate:\$/,/^  api:\$/p' application/deploy/production/compose.yml | grep -q '^      - /app/fiatless\$' && sed -i '/^  migrate:\$/,/^  api:\$/s|^      - /app/fiatless\$|      - /bin/sh\n      - -c\n      - exec /app/fiatless \"\$\$@\"|' application/deploy/production/compose.yml"
        "PC9|the console runs the api's binary|grep -q '^  admin:\$' application/deploy/production/compose.yml && sed -i 's|^  admin:\$|&\n    entrypoint:\n      - /app/fiatless|' application/deploy/production/compose.yml"
        "PC9|the console runs the schema owner's migration|grep -q '^      - console\$' application/deploy/production/compose.yml && sed -i 's|^      - console\$|      - migrate|' application/deploy/production/compose.yml"
        "PC9|the api's entrypoint takes a word of its own|sed -n '/^  api:\$/,/^  admin:\$/p' application/deploy/production/compose.yml | grep -q '^      - /app/fiatless\$' && sed -i '/^  api:\$/,/^  admin:\$/s|^      - /app/fiatless\$|&\n      - hunter2|' application/deploy/production/compose.yml"
        "PC9|the api runs under Docker's init, which keeps its seeds where its own uid reads them|sed -n '/^  api:\$/,/^  admin:\$/p' application/deploy/production/compose.yml | grep -q '^    init: false\$' && sed -i '/^  api:\$/,/^  admin:\$/s|^    init: false\$|    init: true|' application/deploy/production/compose.yml"
        "PC9|the api leaves its init to the daemon's default|sed -n '/^  api:\$/,/^  admin:\$/p' application/deploy/production/compose.yml | grep -q '^    init: false\$' && sed -i '/^  api:\$/,/^  admin:\$/{/^    init: false\$/d}' application/deploy/production/compose.yml"
        "PC9|the migrate job runs under Docker's init, which keeps its secret files where its own uid reads them|sed -n '/^  migrate:\$/,/^  api:\$/p' application/deploy/production/compose.yml | grep -q '^    init: false\$' && sed -i '/^  migrate:\$/,/^  api:\$/s|^    init: false\$|    init: true|' application/deploy/production/compose.yml"
        "PC9|the migrate job leaves its init to the daemon's default|sed -n '/^  migrate:\$/,/^  api:\$/p' application/deploy/production/compose.yml | grep -q '^    init: false\$' && sed -i '/^  migrate:\$/,/^  api:\$/{/^    init: false\$/d}' application/deploy/production/compose.yml"
        "PC9|the console sets an init of its own|grep -q '^  admin:\$' application/deploy/production/compose.yml && sed -i 's|^  admin:\$|&\n    init: true|' application/deploy/production/compose.yml"
        "PC9|a start hook runs in the api|grep -q '^    ports:\$' application/deploy/production/compose.yml && sed -i '0,/^    ports:\$/s||    post_start:\n      - command: [\"/bin/sh\", \"-c\", \"echo hunter2 > /tmp/seed\"]\n&|' application/deploy/production/compose.yml"
        "PC9|a stop hook runs in the api|grep -q '^    ports:\$' application/deploy/production/compose.yml && sed -i '0,/^    ports:\$/s||    pre_stop:\n      - command: [\"/bin/sh\", \"-c\", \"echo hunter2 > /tmp/seed\"]\n&|' application/deploy/production/compose.yml"
        "PC9|the api declares its own health check|sed -n '/^  api:\$/,/^  admin:\$/p' application/deploy/production/compose.yml | grep -q '^      disable: true\$' && sed -i '/^  api:\$/,/^  admin:\$/s|^      disable: true\$|      test: [\"CMD-SHELL\", \"echo hunter2 > /tmp/seed\"]|' application/deploy/production/compose.yml"
        "PC9|the api runs the image's probe again, an exec that holds every seed|sed -n '/^  api:\$/,/^  admin:\$/p' application/deploy/production/compose.yml | grep -q '^      disable: true\$' && sed -i '/^  api:\$/,/^  admin:\$/{/^    healthcheck:\$/,/^      disable: true\$/d}' application/deploy/production/compose.yml && ! sed -n '/^  api:\$/,/^  admin:\$/p' application/deploy/production/compose.yml | grep -q healthcheck"
        "PC9|the api's probe is off and names a test beside it|sed -n '/^  api:\$/,/^  admin:\$/p' application/deploy/production/compose.yml | grep -q '^      disable: true\$' && sed -i '/^  api:\$/,/^  admin:\$/s|^      disable: true\$|&\n      test: [\"CMD\", \"/usr/local/bin/fiatless-health\"]|' application/deploy/production/compose.yml"
        "PC9|the migrate job runs the image's probe, an exec beside its secret files|sed -n '/^  migrate:\$/,/^  api:\$/p' application/deploy/production/compose.yml | grep -q '^      disable: true\$' && sed -i '/^  migrate:\$/,/^  api:\$/{/^    healthcheck:\$/,/^      disable: true\$/d}' application/deploy/production/compose.yml && ! sed -n '/^  migrate:\$/,/^  api:\$/p' application/deploy/production/compose.yml | grep -q healthcheck"
        "PC9|the console turns its probe off|grep -q '^  admin:\$' application/deploy/production/compose.yml && sed -i 's|^  admin:\$|&\n    healthcheck:\n      disable: true|' application/deploy/production/compose.yml"
        "PC9|a flow service builds an image|grep -q '^  api:\$' application/deploy/production/compose.yml && sed -i 's|^  api:\$|  seedsvc: { image: busybox, build: { context: ., args: { ETHEREUM_WALLET_MNEMONIC: hunter2 } } }\n&|' application/deploy/production/compose.yml"
        "PC9|an anchored build bakes a seed inline|grep -q '^name: fiatless\$' application/deploy/production/compose.yml && grep -q '^  api:\$' application/deploy/production/compose.yml && sed -i -e 's|^name: fiatless\$|&\nx-b: \&b { build: { context: ., dockerfile_inline: \"FROM busybox\\\\nENV ETHEREUM_WALLET_MNEMONIC=hunter2\" } }|' -e 's|^  api:\$|&\n    <<: *b|' application/deploy/production/compose.yml"
        "PC9|an added service runs a command|grep -q '^  api:\$' application/deploy/production/compose.yml && sed -i 's|^  api:\$|  seedsvc:\n    image: busybox\n    command: [\"/bin/sh\", \"-c\", \"echo hunter2\"]\n&|' application/deploy/production/compose.yml"
        "PC9|migrate's command carries its DSN again, where every account on the host reads it|sed -n '/^  migrate:\$/,/^  api:\$/p' application/deploy/production/compose.yml | grep -q '^      - migrate\$' && sed -i '/^  migrate:\$/,/^  api:\$/s|^      - migrate\$|&\n      - -database=\${FIATLESS_MIGRATION_DATABASE_URL:?x}|' application/deploy/production/compose.yml"
        "PC9|migrate's environment carries a literal DSN|grep -q '^      FIATLESS_MIGRATION_DATABASE_URL_FILE: /run/secrets/fiatless_migrate/database-url\$' application/deploy/production/compose.yml && sed -i 's|^      FIATLESS_MIGRATION_DATABASE_URL_FILE: .*|      FIATLESS_MIGRATION_DATABASE_URL: postgres://fiatless_schema_owner:hunter2@db.internal/fiatless|' application/deploy/production/compose.yml"
        "PC9|migrate reads its DSN from a file outside its secrets|grep -q '^      FIATLESS_MIGRATION_DATABASE_URL_FILE: /run/secrets/fiatless_migrate/database-url\$' application/deploy/production/compose.yml && sed -i 's|^      FIATLESS_MIGRATION_DATABASE_URL_FILE: .*|      FIATLESS_MIGRATION_DATABASE_URL_FILE: /tmp/hunter2|' application/deploy/production/compose.yml"
        "PC9|another service names a file as the DSN|grep -q '^      CONSOLE_CSP_REPORT_ONLY:' application/deploy/production/compose.yml && sed -i 's|^      CONSOLE_CSP_REPORT_ONLY:|      FIATLESS_MIGRATION_DATABASE_URL_FILE: /run/secrets/fiatless_migrate/database-url\n&|' application/deploy/production/compose.yml"
        "PC9|migrate takes its DSN from nowhere|sed -n '/^  migrate:\$/,/^  api:\$/p' application/deploy/production/compose.yml | grep -q '^      FIATLESS_MIGRATION_DATABASE_URL_FILE: ' && sed -i '/^  migrate:\$/,/^  api:\$/{/^    environment:\$/d;/^      FIATLESS_MIGRATION_DATABASE_URL_FILE: /d}' application/deploy/production/compose.yml && ! grep -q 'FIATLESS_MIGRATION_DATABASE_URL' application/deploy/production/compose.yml"
        "PC9|a required input's message holds a URL with a password|grep -q 'FIATLESS_API_PORT:?' application/deploy/production/compose.yml && sed -i 's|\${FIATLESS_API_PORT:?[^}]*}|\${FIATLESS_API_PORT:?postgres://u:hunter2@db.internal/x}|' application/deploy/production/compose.yml"
        "PC9|a top-level key holds a URL with a password|test -f application/deploy/production/compose.yml && printf '\"x-postgres://u:hunter2@db.internal/x\": 1\n' >> application/deploy/production/compose.yml"
        "PC9|compose cannot render the composition|test -f application/deploy/production/compose.yml && printf 'services: [\n' >> application/deploy/production/compose.yml"
        "PC9|a required input is followed by a value|grep -q '^      CONSOLE_CSP_REPORT_ONLY:' application/deploy/production/compose.yml && sed -i 's|^      CONSOLE_CSP_REPORT_ONLY: .*|      CONSOLE_CSP_REPORT_ONLY: \${FIATLESS_API_PORT:?x}hunter2|' application/deploy/production/compose.yml"
        "PC9|the api shares the host's network, which publishes every port it listens on|grep -q '^    ports:\$' application/deploy/production/compose.yml && sed -i '0,/^    ports:\$/s||    network_mode: host\n&|' application/deploy/production/compose.yml"
        "PC9|a migration job shares the host's network|grep -q '^  migrate:\$' application/deploy/production/compose.yml && sed -i 's|^  migrate:\$|&\n    network_mode: host|' application/deploy/production/compose.yml"
        "PC9|the api shares the host's process namespace|grep -q '^    ports:\$' application/deploy/production/compose.yml && sed -i '0,/^    ports:\$/s||    pid: host\n&|' application/deploy/production/compose.yml"
        "PC9|the api shares the host's IPC namespace|grep -q '^    ports:\$' application/deploy/production/compose.yml && sed -i '0,/^    ports:\$/s||    ipc: host\n&|' application/deploy/production/compose.yml"
        "PC9|the api runs as root|grep -q '^    ports:\$' application/deploy/production/compose.yml && sed -i '0,/^    ports:\$/s||    user: root\n&|' application/deploy/production/compose.yml"
        "PC9|the admin runs privileged|grep -q '^  admin:\$' application/deploy/production/compose.yml && sed -i 's|^  admin:\$|&\n    privileged: true|' application/deploy/production/compose.yml"
        "PC9|the admin gains a capability|grep -q '^  admin:\$' application/deploy/production/compose.yml && sed -i 's|^  admin:\$|&\n    cap_add: [SYS_ADMIN]|' application/deploy/production/compose.yml"
        "PC9|the api drops its seccomp profile|sed -n '/^  api:\$/,/^  admin:\$/p' application/deploy/production/compose.yml | grep -q '^      - no-new-privileges:true\$' && sed -i '/^  api:\$/,/^  admin:\$/s/^      - no-new-privileges:true\$/&\n      - seccomp:unconfined/' application/deploy/production/compose.yml"
        "PC9|the services' roots go writable|grep -q '^    read_only: true\$' application/deploy/production/compose.yml && sed -i 's/^    read_only: true\$/    read_only: false/' application/deploy/production/compose.yml"
        "PC9|the api mounts the Docker socket|grep -q '^    ports:\$' application/deploy/production/compose.yml && sed -i '0,/^    ports:\$/s||    volumes: [\"/var/run/docker.sock:/var/run/docker.sock\"]\n&|' application/deploy/production/compose.yml"
        "PASS|compose warns on stderr while the composition renders|grep -q '^name: fiatless\$' application/deploy/production/compose.yml && sed -i 's|^name: fiatless\$|version: \"3.9\"\n&|' application/deploy/production/compose.yml"
        "PC10|the deploy page prints the whole render again|grep -q 'compose.yml config --quiet\$' application/frontend/docs-site/operate/install/deploy.md && sed -i 's|compose.yml config --quiet\$|compose.yml config|' application/frontend/docs-site/operate/install/deploy.md"
        "PC10|a runbook pipes the whole render to jq|mkdir -p application/frontend/docs-site/operate && printf '\x60\x60\x60sh\ndocker compose -f compose.yml config --format json |\n  jq .\n\x60\x60\x60\n' > application/frontend/docs-site/operate/zz-shape.md"
        "PC10|a runbook pipes every service to jq|mkdir -p application/frontend/docs-site/operate && printf '\x60\x60\x60sh\ndocker compose -f compose.yml config --format json |\n  jq -r \047.services\047\n\x60\x60\x60\n' > application/frontend/docs-site/operate/zz-shape.md"
        "PC10|a runbook reads a service's environment through jq|mkdir -p application/frontend/docs-site/operate && printf '\x60\x60\x60sh\ndocker compose -f compose.yml config --format json |\n  jq -r \047.services.api.environment\047\n\x60\x60\x60\n' > application/frontend/docs-site/operate/zz-shape.md"
        "PC10|a runbook reads the migrate job's command, its DSN with it, through jq|mkdir -p application/frontend/docs-site/operate && printf '\x60\x60\x60sh\ndocker compose -f compose.yml config --format json |\n  jq -r \047.services.migrate.command\047\n\x60\x60\x60\n' > application/frontend/docs-site/operate/zz-shape.md"
        "PC10|a runbook adds a second path to its jq read|mkdir -p application/frontend/docs-site/operate && printf '\x60\x60\x60sh\ndocker compose -f compose.yml config --format json |\n  jq -r \047.services.migrate.image, .services.api.environment\047\n\x60\x60\x60\n' > application/frontend/docs-site/operate/zz-shape.md"
        "PASS|a runbook reads another service's image through jq|mkdir -p application/frontend/docs-site/operate && printf '\x60\x60\x60sh\ndocker compose -f compose.yml config --format json |\n  jq -r \047.services.api.image\047\n\x60\x60\x60\n' > application/frontend/docs-site/operate/zz-shape.md"
        "PC10|a runbook writes the whole render to a file|test -f application/frontend/docs-site/operate/install/deploy.md && printf '\x60\x60\x60sh\ndocker compose --env-file operator.env -f compose.yml config -o render.yml\n\x60\x60\x60\n' >> application/frontend/docs-site/operate/install/deploy.md"
        "PC10|the operator pages are missing|test -d application/frontend/docs-site && rm -rf application/frontend/docs-site"
        "PC10|the clean shell reads ~/.bashrc again|grep -q 'bash --noprofile --norc' application/frontend/docs-site/operate/install/deploy.md && sed -i 's|bash --noprofile --norc|bash|' application/frontend/docs-site/operate/install/deploy.md"
        "PASS|a runbook names compose config in prose|test -f application/frontend/docs-site/operate/install/deploy.md && printf '\nNever print docker compose config whole; it inlines every env_file.\n' >> application/frontend/docs-site/operate/install/deploy.md"
        "PC10|a runbook hides only the render's stderr|mkdir -p application/frontend/docs-site/operate && printf '\x60\x60\x60sh\ndocker compose --env-file o.env -f compose.yml config 2>/dev/null\n\x60\x60\x60\n' > application/frontend/docs-site/operate/zz-shape.md"
        "PC10|a runbook renders whole after a quiet check on the same line|mkdir -p application/frontend/docs-site/operate && printf '\x60\x60\x60sh\ndocker compose -f compose.yml config --quiet && docker compose -f compose.yml config\n\x60\x60\x60\n' > application/frontend/docs-site/operate/zz-shape.md"
        "PC10|a runbook renders whole when its quiet check fails|mkdir -p application/frontend/docs-site/operate && printf '\x60\x60\x60sh\ndocker compose -f compose.yml config --quiet || docker compose -f compose.yml config\n\x60\x60\x60\n' > application/frontend/docs-site/operate/zz-shape.md"
        "PC10|a runbook renders whole after a jq read on the same line|mkdir -p application/frontend/docs-site/operate && printf '\x60\x60\x60sh\ndocker compose -f compose.yml config --format json | jq -r .services.api.image; docker compose -f compose.yml config\n\x60\x60\x60\n' > application/frontend/docs-site/operate/zz-shape.md"
        "PC10|a runbook renders whole beside a quiet check sent to the background|mkdir -p application/frontend/docs-site/operate && printf '\x60\x60\x60sh\ndocker compose -f compose.yml config --quiet & docker compose -f compose.yml config\n\x60\x60\x60\n' > application/frontend/docs-site/operate/zz-shape.md"
        "PC10|a runbook renders whole with docker-compose|mkdir -p application/frontend/docs-site/operate && printf '\x60\x60\x60sh\ndocker-compose -f compose.yml config\n\x60\x60\x60\n' > application/frontend/docs-site/operate/zz-shape.md"
        "PC10|a runbook renders whole with docker's own flags before compose|mkdir -p application/frontend/docs-site/operate && printf '\x60\x60\x60sh\ndocker --context prod compose -f compose.yml config\n\x60\x60\x60\n' > application/frontend/docs-site/operate/zz-shape.md"
        "PC10|a runbook renders whole through a variable|mkdir -p application/frontend/docs-site/operate && printf '\x60\x60\x60sh\nDC=\"docker compose -f compose.yml\"\n\$DC config\n\x60\x60\x60\n' > application/frontend/docs-site/operate/zz-shape.md"
        "PC10|a runbook renders whole inside a command substitution|mkdir -p application/frontend/docs-site/operate && printf '\x60\x60\x60sh\necho \"\$(docker compose -f compose.yml config)\"\n\x60\x60\x60\n' > application/frontend/docs-site/operate/zz-shape.md"
        "PC10|a runbook renders whole in a ~~~ fence|mkdir -p application/frontend/docs-site/operate && printf '~~~sh\ndocker compose -f compose.yml config\n~~~\n' > application/frontend/docs-site/operate/zz-shape.md"
        "PC10|a runbook renders whole in an indented block|mkdir -p application/frontend/docs-site/operate && printf 'Check it:\n\n    docker compose -f compose.yml config\n' > application/frontend/docs-site/operate/zz-shape.md"
        "PC10|a runbook renders whole in inline code|mkdir -p application/frontend/docs-site/operate && printf 'Run \x60docker compose -f compose.yml config\x60 to see it.\n' > application/frontend/docs-site/operate/zz-shape.md"
        "PC10|a runbook renders whole in inline code across a line break|mkdir -p application/frontend/docs-site/operate && printf 'Run \x60docker compose -f\ncompose.yml config\x60 to see it.\n' > application/frontend/docs-site/operate/zz-shape.md"
        "PC10|the README renders whole|test -f README.md && printf '\n\x60\x60\x60sh\ndocker compose -f application/deploy/local/compose.yml config\n\x60\x60\x60\n' >> README.md"
        "PC10|CONTRIBUTING renders whole|test -f CONTRIBUTING.md && printf '\n\x60\x60\x60sh\ndocker compose -f application/deploy/local/compose.yml config\n\x60\x60\x60\n' >> CONTRIBUTING.md"
        "PASS|a runbook sends the render's stdout and stderr to /dev/null|mkdir -p application/frontend/docs-site/operate && printf '\x60\x60\x60sh\ndocker compose -f compose.yml config >/dev/null 2>&1\n\x60\x60\x60\n' > application/frontend/docs-site/operate/zz-shape.md"
        "PASS|a runbook validates in inline code|mkdir -p application/frontend/docs-site/operate && printf 'Validate with \x60docker compose -f compose.yml config --quiet\x60 first.\n' > application/frontend/docs-site/operate/zz-shape.md"
        "PC10|a runbook turns the quiet flag off|mkdir -p application/frontend/docs-site/operate && printf '\x60\x60\x60sh\ndocker compose -f compose.yml config --quiet=false\n\x60\x60\x60\n' > application/frontend/docs-site/operate/zz-shape.md"
        "PC10|a runbook turns a summary flag off after setting it|mkdir -p application/frontend/docs-site/operate && printf '\x60\x60\x60sh\ndocker compose -f compose.yml config --images --images=0\n\x60\x60\x60\n' > application/frontend/docs-site/operate/zz-shape.md"
        "PC10|a runbook turns the short quiet flag off in quotes|mkdir -p application/frontend/docs-site/operate && printf '\x60\x60\x60sh\ndocker compose -f compose.yml config -q=\"F\"\n\x60\x60\x60\n' > application/frontend/docs-site/operate/zz-shape.md"
        "PASS|a runbook sets the quiet flag true|mkdir -p application/frontend/docs-site/operate && printf '\x60\x60\x60sh\ndocker compose -f compose.yml config -q=true\n\x60\x60\x60\n' > application/frontend/docs-site/operate/zz-shape.md"
        "PC10|an operator page renders whole|mkdir -p application/frontend/docs-site/operate/connect && printf '\x60\x60\x60sh\ndocker compose -f compose.yml config\n\x60\x60\x60\n' > application/frontend/docs-site/operate/connect/zz-shape.md"
        "PC10|an operator page starts a clean shell that reads the profile|mkdir -p application/frontend/docs-site/operate && printf '\x60\x60\x60sh\nenv -i bash -c true\n\x60\x60\x60\n' > application/frontend/docs-site/operate/zz-shell.md"
        "PASS|a page in the docs site's installed dependencies is no page of this repository|mkdir -p application/frontend/docs-site/node_modules/vitepress && printf '\x60\x60\x60sh\ndocker compose -f compose.yml config\n\x60\x60\x60\n' > application/frontend/docs-site/node_modules/vitepress/README.md"
        "PC11|a base image is pinned by tag again|grep -q '^FROM alpine:3.25@sha256:' application/deploy/Dockerfile && sed -i 's|^FROM alpine:3.25@sha256:[0-9a-f]*|FROM alpine:3.25|' application/deploy/Dockerfile"
        "PC11|the Dockerfile syntax frontend floats again|grep -q '^# syntax=docker/dockerfile:1.7@sha256:' application/deploy/Dockerfile && sed -i 's|^# syntax=docker/dockerfile:1.7@sha256:[0-9a-f]*\$|# syntax=docker/dockerfile:1.7|' application/deploy/Dockerfile"
        "PC11|a build stage starts from an ARG-named image|grep -q '^FROM alpine:3.25@sha256:' application/deploy/Dockerfile && sed -i 's|^FROM alpine:3.25@sha256:[0-9a-f]* AS omnibus|ARG BASE=alpine:3.25\nFROM \${BASE} AS omnibus|' application/deploy/Dockerfile"
        "PC11|the console's bundle takes a package as soon as it is published|grep -q '^ENV NPM_CONFIG_MIN_RELEASE_AGE=7\$' application/deploy/Dockerfile && sed -i '/^ENV NPM_CONFIG_MIN_RELEASE_AGE=/d' application/deploy/Dockerfile"
        "PC11|a CI scanner image floats on latest|grep -q 'trivy:0.76.2@sha256:' .github/workflows/ci.yml && sed -i 's|trivy:0.76.2@sha256:[0-9a-f]*|trivy:latest|' .github/workflows/ci.yml"
        "PC11|a CI scanner digest is cut short|grep -q 'syft:v1.56.0@sha256:' .github/workflows/ci.yml && sed -i 's|\(syft:v1.56.0@sha256:[0-9a-f]\{12\}\)[0-9a-f]*|\1|' .github/workflows/ci.yml"
        "PC11|the scanner that gates floats on latest|grep -q 'trivy:0.76.2@sha256:' .github/workflows/security.yml && sed -i 's|trivy:0.76.2@sha256:[0-9a-f]*|trivy:latest|' .github/workflows/security.yml"
        "PC11|the lint image floats on its tag|grep -q 'golangci-lint:v2.15.0-alpine@sha256:' .github/workflows/ci.yml && sed -i 's|golangci-lint:v2.15.0-alpine@sha256:[0-9a-f]*|golangci-lint:v2.15.0-alpine|' .github/workflows/ci.yml"
        "PC11|the promtool image floats on its tag|grep -q 'prometheus:v3.5.0@sha256:' .github/workflows/ci.yml && sed -i 's|prometheus:v3.5.0@sha256:[0-9a-f]*|prometheus:v3.5.0|' .github/workflows/ci.yml"
        "PC11|the security workflow is gone|test -f .github/workflows/security.yml && rm .github/workflows/security.yml"
        "PC11|another workflow names an image by tag|test -d .github/workflows && printf 'jobs:\n  zz:\n    container:\n      image: alpine:3.25\n' > .github/workflows/zz.yml"
        "PASS|a stage builds from an earlier stage|test -f application/deploy/Dockerfile && printf '\nFROM backend-builder AS extra\nRUN true\n' >> application/deploy/Dockerfile"
        "PC12|the seed library's recorded hash changes|grep -q '^github.com/tyler-smith/go-bip39 v1.1.0 h1:' application/backend/go.sum && sed -i 's|^github.com/tyler-smith/go-bip39 v1.1.0 h1:.*|github.com/tyler-smith/go-bip39 v1.1.0 h1:AAAAmwrMargf3BSLRRCalXT93Ns6pQJIjYQN2nyfOP8=|' application/backend/go.sum"
        "PC12|the seed library is upgraded|grep -q 'github.com/tyler-smith/go-bip39 v1.1.0' application/backend/go.mod && sed -i 's|github.com/tyler-smith/go-bip39 v1.1.0|github.com/tyler-smith/go-bip39 v1.1.1|' application/backend/go.mod application/backend/go.sum"
        "PC12|the seed library is replaced by a fork|test -f application/backend/go.mod && printf '\nreplace github.com/tyler-smith/go-bip39 => github.com/someone/go-bip39 v1.1.0\n' >> application/backend/go.mod"
        "PC12|the seed library is replaced in a block|test -f application/backend/go.mod && printf '\nreplace (\n\tgithub.com/tyler-smith/go-bip39 v1.1.0 => ../bip39\n)\n' >> application/backend/go.mod"
        "PC12|a second version of the seed library joins go.sum|test -f application/backend/go.sum && printf 'github.com/tyler-smith/go-bip39 v1.1.1 h1:AAAA=\n' >> application/backend/go.sum"
        "PC13|the role bootstrap stops turning the console's JIT off|grep -q '^ALTER ROLE fiatless_admin SET jit = off;' application/deploy/bootstrap-db-roles.sh && sed -i '/^ALTER ROLE fiatless_admin SET jit = off;/d' application/deploy/bootstrap-db-roles.sh"
        "PC13|the console's JIT setting is only a comment|grep -q '^ALTER ROLE fiatless_admin SET jit = off;' application/deploy/bootstrap-db-roles.sh && sed -i 's|^ALTER ROLE fiatless_admin SET jit = off;|-- &|' application/deploy/bootstrap-db-roles.sh"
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

        # A PASS case breaks nothing the contract guards, so the verifier must still pass.
        if [[ $expected == PASS ]]; then
            if [[ $status -eq 0 ]]; then
                printf 'ok   PASS passes when %s\n' "$description"
            else
                printf 'SELF-TEST FAIL: %s -> the verifier failed:\n%s\n' "$description" "$output" >&2
                bad=$((bad + 1))
            fi
        elif [[ $status -eq 0 ]]; then
            printf 'SELF-TEST FAIL: %s -> the verifier still passed\n' "$description" >&2
            bad=$((bad + 1))
        # Never printf | grep -q under pipefail: grep exiting at its match fails the line-by-line printf on a busy host.
        elif [[ $output != *"FAIL $expected "* ]]; then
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

    # A missing tool is named by PC9, never read as a broken composition.
    local tool bin
    for tool in 'jq|jq is not on PATH' 'docker|docker compose is not available'; do
        cases=$((cases + 1))
        sandbox=$(mktemp -d)
        bin=$(mktemp -d)
        populate_sandbox "$sandbox"
        path_without "${tool%%|*}" "$bin"
        output=$(PATH=$bin FIATLESS_CONTRACT_ROOT=$sandbox "$SELF" 2>&1)
        status=$?
        rm -rf "$sandbox" "$bin"
        if [[ $status -ne 0 && $output == *"FAIL PC9  ${tool#*|}"* ]]; then
            printf 'ok   PC9  fails naming the tool when %s\n' "${tool#*|}"
        else
            printf 'SELF-TEST FAIL: with %s missing the verifier did not name it in PC9:\n%s\n' "${tool%%|*}" \
                "$output" >&2
            bad=$((bad + 1))
        fi
    done

    # A compose older than 2.40.3 is named by PC9 too; the version is compared as numbers, not text.
    local reported real_docker
    real_docker=$(command -v docker)
    for reported in 2.40.2 2.9.99 '' 2.40.3; do
        cases=$((cases + 1))
        sandbox=$(mktemp -d)
        bin=$(mktemp -d)
        populate_sandbox "$sandbox"
        printf '#!/usr/bin/env bash\nif [[ "$*" == "compose version --short" ]]; then echo %q; exit 0; fi\nexec %q "$@"\n' \
            "$reported" "$real_docker" >"$bin/docker"
        chmod +x "$bin/docker"
        output=$(PATH=$bin:$PATH FIATLESS_CONTRACT_ROOT=$sandbox "$SELF" 2>&1)
        status=$?
        rm -rf "$sandbox" "$bin"
        if [[ $reported == 2.40.3 ]]; then
            if [[ $status -eq 0 ]]; then
                printf 'ok   PASS passes when docker compose reports %s\n' "$reported"
            else
                printf 'SELF-TEST FAIL: docker compose reporting %s failed the verifier:\n%s\n' "$reported" "$output" >&2
                bad=$((bad + 1))
            fi
        elif [[ $status -ne 0 &&
            $output == *"FAIL PC9  docker compose reports version ${reported:-none}, and this check needs $MINIMUM_COMPOSE"* ]]; then
            printf 'ok   PC9  fails naming the version when docker compose reports %s\n' "${reported:-none}"
        else
            printf 'SELF-TEST FAIL: docker compose reporting %s was not named in PC9:\n%s\n' "${reported:-none}" \
                "$output" >&2
            bad=$((bad + 1))
        fi
    done

    # So is an Engine older than 28.0.0, or none answering.
    for reported in 27.5.1 9.99.0 '' 28.0.0; do
        cases=$((cases + 1))
        sandbox=$(mktemp -d)
        bin=$(mktemp -d)
        populate_sandbox "$sandbox"
        printf '#!/usr/bin/env bash\nif [[ "$*" == "version --format {{.Server.Version}}" ]]; then echo %q; exit 0; fi\nexec %q "$@"\n' \
            "$reported" "$real_docker" >"$bin/docker"
        chmod +x "$bin/docker"
        output=$(PATH=$bin:$PATH FIATLESS_CONTRACT_ROOT=$sandbox "$SELF" 2>&1)
        status=$?
        rm -rf "$sandbox" "$bin"
        if [[ $reported == 28.0.0 ]]; then
            if [[ $status -eq 0 ]]; then
                printf 'ok   PASS passes when the Docker Engine reports %s\n' "$reported"
            else
                printf 'SELF-TEST FAIL: the Docker Engine reporting %s failed the verifier:\n%s\n' "$reported" "$output" >&2
                bad=$((bad + 1))
            fi
        elif [[ $status -ne 0 &&
            $output == *"FAIL PC9  the Docker Engine reports version ${reported:-none}, and Fiatless needs $MINIMUM_ENGINE"* ]]; then
            printf 'ok   PC9  fails naming the version when the Docker Engine reports %s\n' "${reported:-none}"
        else
            printf 'SELF-TEST FAIL: the Docker Engine reporting %s was not named in PC9:\n%s\n' "${reported:-none}" \
                "$output" >&2
            bad=$((bad + 1))
        fi
    done

    if [[ $bad -gt 0 ]]; then
        printf '\n%d of %d self-test cases did not produce the expected result.\n' "$bad" "$cases" >&2
        return 1
    fi
    printf '\nAll %d cases produced the expected result: every check above can fail.\n' "$cases"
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
