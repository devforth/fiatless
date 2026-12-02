#!/usr/bin/env bash
#
# verify-solana-node.sh — check that a Solana RPC endpoint can serve the lane
# BEFORE the backend is pointed at it.
#
# WHY THIS EXISTS
#
# This gateway is self-hosted and provider-neutral: an operator points it at
# their own validator, a hosted endpoint, or a public node, and nothing in the
# code is tuned to any one of them. The cost of that freedom is that a node can
# be perfectly healthy and still be unable to serve this lane, and the failure
# arrives as `Failed to initialize services` in a restart loop rather than as an
# answer. On 2026-09-17 a paid provider's free tier lost four hours that way:
# everything worked except one method's range limit.
#
# So the requirements are written down here, as executable checks, and an
# operator can run this before changing a single line of configuration.
#
# WHAT IT CHECKS, AND WHY EACH ONE IS HERE
#
#   SN1  the endpoint answers getLatestBlockhash at `finalized`
#        The scanner reads at finalized and nothing else; SOLANA_CANONICAL_
#        CONFIRMATIONS=1 is only honest at that commitment. Its head is that
#        answer's slot and blockhash, one call that spends nothing of a
#        provider's getBlock cap.
#
#   SN2  its genesis hash is the network you meant
#        chain_runtime_identities is immutable once written. A node serving a
#        different cluster is refused at provisioning, not silently ingested.
#
#   SN3  getBlocks accepts a 64-slot span
#        A Solana slot may hold no block, ever. The only way to prove a slot is
#        empty rather than unreached is to make the node name a block it
#        produced LATER whose parent is below the slot, and that window must
#        exceed the longest run of consecutive skips. A node pruned past the
#        slot lists later blocks too; their parent gives it away, and the
#        scanner waits on it as solana_node_history_unavailable. See
#        skipConfirmLookahead in internal/chainsync/solana/source.go.
#
#   SN4  getFirstAvailableBlock is at or below SOLANA_HISTORY_FLOOR_SLOT
#        The history lane refuses a node whose block store starts above the
#        floor, and every new deposit wallet's history fails with
#        history_solana_ledger_floor_incomplete. Pass the floor you configure as
#        the third argument; 0, the setting's default, asks for a full archive.
#        Raising the floor to fit a node is safe only where no deposit wallet
#        needs a slot below it: the history of a wallet allocated earlier would
#        be marked complete without its older deposits.
#
#   SN5  getBlock answers as the scanner asks: encoding json, transactionDetails
#        accounts, maxSupportedTransactionVersion 1
#        The scanner reads the validator's own parse of each transaction, never
#        a wire encoding. A node refuses the WHOLE block, not the offending
#        transaction, when the caller declares a lower version than any
#        transaction in it, and it checks that only on a read with
#        transactions. Devnet has carried v1 since September 2026. The block
#        must carry its one transaction list and its blockHeight: payouts and
#        sweeps sign under the scanner's block and count a blockhash's age in
#        heights, so a node without them stops every Solana send.
#
#   SN6  getSignaturesForAddress answers
#        The history lane walks an address's signature index rather than blocks.
#        This index is NOT accepted as a completeness proof on any cluster: only
#        a floor this deployment recorded when it allocated the address is.
#
# WHAT IT DELIBERATELY DOES NOT CHECK
#
#   Whether a busy node is a bad node. A check refused for rate (HTTP 429, a
#   503 with Retry-After, or JSON-RPC error 429, whatever the body or message
#   says) is reported as INCONCLUSIVE rather than FAIL and the script exits 3:
#   rate says nothing about capability, and reporting otherwise would send an
#   operator to change a node that was merely busy.
#
#   Sustained rate. It prints what it saw and calls it an observation, never a
#   verdict: the public node passes a 50-request burst and still cannot sustain
#   the lane, because its cap is per method while the scanner spends its budget
#   across several at once. Only running the lane proves the rate. Pricing
#   models are likewise out of scope — compute units, credits and requests are
#   a provider's billing choice and no requirement here is expressed in them.
#
# USAGE
#   SOLANA_NODE_URL_FILE=<file> scripts/nodes/verify-solana-node.sh - [expected-network] [history-floor-slot]
#   scripts/nodes/verify-solana-node.sh - ...   (reads SOLANA_NODE_URL from the environment)
#     expected-network: devnet (default) | mainnet | testnet
#     history-floor-slot: SOLANA_HISTORY_FLOOR_SLOT as configured (default 0)
#   A URL given as the first argument still works, but any user of the host sees it in the process list and it stays
#   in the shell history: give a keyed URL through the file or the environment instead.
#
# The URL's key is never printed or put on a command line: curl reads it from its standard input, output names the
# scheme and host only, and of
# the node's answers only a JSON-RPC error code, an HTTP status, a slot number or
# a known cluster's name. A node may echo what it was sent, which curl decodes first, so
# no redaction of its free text could be trusted.
set -u

URL=${1:-}
if [ -z "$URL" ] || [ "$URL" = - ]; then
  if [ -n "${SOLANA_NODE_URL_FILE:-}" ]; then URL=$(cat -- "$SOLANA_NODE_URL_FILE") || exit 2
  else URL=${SOLANA_NODE_URL:-}; fi
fi
[ -n "$URL" ] || { echo "usage: SOLANA_NODE_URL_FILE=<file> verify-solana-node.sh - [devnet|mainnet|testnet] [history-floor-slot]"; exit 2; }
# curl's config syntax: a backslash and a double quote are escaped inside the quotes.
CURL_URL="url = \"$(printf '%s' "$URL" | sed 's/[\\"]/\\&/g')\""
WANT="${2:-devnet}"
FLOOR="${3:-0}"
case "$FLOOR" in ''|*[!0-9]*) echo "history-floor-slot '$FLOOR' is not a slot number"; exit 2 ;; esac
HOST=$(printf '%s' "$URL" | sed -nE \
  's#^([A-Za-z][A-Za-z0-9+.-]*://)([^/?#]*@)?([A-Za-z0-9.-]+(:[0-9]+)?|\[[0-9A-Fa-f:.]+\](:[0-9]+)?)([/?#].*)?$#\1\3#p')
HOST=${HOST:-"(not shown: the URL names no scheme and plain host)"}

genesis() {
  case "$1" in
    devnet)  echo EtWTRABZaYq6iMfeYKouRu166VU2xqa1wcaWoxPkrZBG ;;
    mainnet) echo 5eykt4UsFv8P8NJdTREpY1vzqKqZKvdpKuc147dw2N9d ;;
    testnet) echo 4uhcVJyU9pJkvQyS88uRDiswHXSCkY3zQawwpjk2NsNY ;;
  esac
}
WANT_GENESIS=$(genesis "$WANT")
[ -n "$WANT_GENESIS" ] || { echo "unknown network '$WANT' (want devnet, mainnet or testnet)"; exit 2; }

ANSWER=$(mktemp -d) || exit 2
trap 'rm -rf "$ANSWER"' EXIT
# Sets BODY (the answer without whitespace, so a pretty-printed one matches as well), STATUS (its HTTP status) and
# RATE (set when the node refused for rate).
call() {
  : >"$ANSWER/body"; : >"$ANSWER/headers"
  STATUS=$(printf '%s\n' "$CURL_URL" | curl -s -m 25 -K - -D "$ANSWER/headers" -o "$ANSWER/body" -w '%{http_code}' \
    -X POST -H 'Content-Type: application/json' --data "$1")
  BODY=$(tr -d ' \t\r\n' <"$ANSWER/body")
  RATE=$(throttled && echo 1)
}
pass=0; fail=0; unknown=0
ok()   { pass=$((pass+1)); printf '  PASS  %s\n' "$1"; }
bad()  { fail=$((fail+1)); printf '  FAIL  %s\n' "$1"; }
note() { printf '  note  %s\n' "$1"; }
# The node's JSON-RPC error code or HTTP status, never its text.
why() {
  local code
  code=$(printf '%s' "$BODY" | grep -oE '"code":-?[0-9]+' | head -1 | cut -d: -f2)
  if [ -n "$code" ]; then echo "JSON-RPC error $code"
  elif [ "${STATUS:-000}" = 000 ]; then echo "no answer"
  elif [ "$STATUS" != 200 ]; then echo "HTTP $STATUS"
  elif [ -z "$BODY" ]; then echo "an empty answer"
  else echo "an answer that is not the JSON-RPC result this check needs"; fi
}

# A BUSY NODE IS NOT AN INCAPABLE NODE, and conflating the two is the exact
# mistake this script exists to prevent. Running it three times in a row
# against a public node made getBlocks answer 429 and the first version of this
# script reported "3 of 6 requirements unmet" for an endpoint that had passed
# 6 of 6 a minute earlier. A rate refusal says nothing about capability, so it
# gets its own outcome and the verdict stays honest by refusing to conclude.
# Rate is read from the status and the JSON-RPC code alone: a capability refusal
# may well mention a rate limit in its message.
throttled() {
  [ "$STATUS" = 429 ] || { [ "$STATUS" = 503 ] && grep -qi '^retry-after:' "$ANSWER/headers"; } ||
    printf '%s' "$BODY" | grep -qE '"code":-?429([^0-9]|$)'
}
inconclusive() { unknown=$((unknown+1)); printf '  ????  %s\n' "$1"; }
# Passes only on the result the scanner needs: no answer, an HTML page or an error is never a pass.
judge() { # judge <label> <result pattern>, on the last call's answer
  if [ -n "$RATE" ]; then inconclusive "$1: node refused for RATE, capability unknown — retry when idle"
  elif printf '%s' "$BODY" | grep -qE "$2"; then ok "$1"
  else bad "$1: $(why)"; fi
}
ARRAY='"result":\['

echo "endpoint: $HOST"
echo "expected: $WANT"

# SN1. Every later check needs HEAD, so this one exits early — but it makes the
# same rate-versus-capability distinction as the rest, because the first thing
# a hammered node does is refuse this call.
call '{"jsonrpc":"2.0","id":1,"method":"getLatestBlockhash","params":[{"commitment":"finalized"}]}'
HEAD=$(printf '%s' "$BODY" | grep -oE '"context":\{[^}]*"slot":[0-9]{6,}' | grep -oE '[0-9]{6,}$' | head -1)
if [ -n "${HEAD:-}" ] && printf '%s' "$BODY" | grep -qE '"blockhash":"[1-9A-HJ-NP-Za-km-z]{32,44}"'; then
  ok "SN1 getLatestBlockhash at finalized -> slot $HEAD"
elif [ -n "$RATE" ]; then
  inconclusive "SN1 getLatestBlockhash at finalized: node refused for RATE, capability unknown"
  echo
  echo "INCONCLUSIVE — the node was refusing for rate before anything could be judged"
  echo "              run it again when the node is idle"
  exit 3
else
  bad "SN1 getLatestBlockhash at finalized: $(why)"
  echo
  echo "NOT USABLE — 1 of 6 requirements unmet"
  exit 1
fi

# SN2
call '{"jsonrpc":"2.0","id":1,"method":"getGenesisHash"}'
GEN=$(printf '%s' "$BODY" | grep -oE '"result":"[^"]+' | cut -c11-)
serves="no cluster this script knows"
for network in devnet mainnet testnet; do [ "$GEN" = "$(genesis "$network")" ] && serves=$network; done
if [ "$GEN" = "$WANT_GENESIS" ]; then ok "SN2 genesis hash is $WANT"
elif [ -n "$RATE" ]; then inconclusive "SN2 getGenesisHash: node refused for RATE, capability unknown — retry when idle"
elif [ -z "$GEN" ]; then bad "SN2 getGenesisHash: $(why)"
else bad "SN2 the node serves $serves, not $WANT — the identity row is immutable and would refuse"; fi

# SN3: the span the skip proof requires.
s=$((HEAD-84)); e=$((s+64))
call "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"getBlocks\",\"params\":[$s,$e,{\"commitment\":\"finalized\"}]}"
judge "SN3 getBlocks over 64 slots (skip proof)" "$ARRAY"

# SN4: both slots named, the node's and the floor's.
call '{"jsonrpc":"2.0","id":1,"method":"getFirstAvailableBlock"}'
FIRST=$(printf '%s' "$BODY" | grep -oE '"result":[0-9]+' | grep -oE '[0-9]+$' | head -1)
if [ -n "$RATE" ]; then inconclusive "SN4 getFirstAvailableBlock: node refused for RATE, capability unknown — retry when idle"
elif [ -z "$FIRST" ]; then bad "SN4 getFirstAvailableBlock: $(why)"
elif [ "$FIRST" -le "$FLOOR" ]; then ok "SN4 first available block $FIRST at or below the history floor $FLOOR"
else bad "SN4 first available block $FIRST is above the history floor $FLOOR: every new deposit wallet's history would fail; use a node that keeps blocks from $FLOOR, and raise SOLANA_HISTORY_FLOOR_SLOT to $FIRST only where no deposit wallet needs an earlier slot (a wallet's history would be marked complete without its older deposits)"; fi

# SN5: the block, its one transaction list and its height, as the scanner and the signer need them.
call "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"getBlock\",\"params\":[$((HEAD-200)),{\"encoding\":\"json\",\"commitment\":\"finalized\",\"transactionDetails\":\"accounts\",\"maxSupportedTransactionVersion\":1,\"rewards\":false}]}"
SN5="SN5 getBlock as json accounts at maxSupportedTransactionVersion 1"
if [ -n "$RATE" ] || ! printf '%s' "$BODY" | grep -qE '"result":\{.*"blockhash":"'; then judge "$SN5" '"result":\{.*"blockhash":"'
elif [ "$(printf '%s' "$BODY" | grep -oE '"transactions":\[' | wc -l)" -ne 1 ]; then
  bad "$SN5: the block carries no transaction list, or more than one, so the scanner waits on it as solana_node_answer_malformed"
elif ! printf '%s' "$BODY" | grep -qE '"blockHeight":[1-9][0-9]*([,}]|$)'; then
  bad "$SN5: the block carries no blockHeight, so every Solana payout and sweep would wait for a block to sign under"
else ok "$SN5, with its transaction list and height"; fi

# SN6
call '{"jsonrpc":"2.0","id":1,"method":"getSignaturesForAddress","params":["So11111111111111111111111111111111111111112",{"limit":1}]}'
judge "SN6 getSignaturesForAddress" "$ARRAY"

# Observation, never a verdict. See the header.
refused=0
for i in $(seq 0 29); do
  call "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"getBlock\",\"params\":[$((HEAD-300+i)),{\"encoding\":\"base64\",\"commitment\":\"finalized\",\"transactionDetails\":\"none\",\"maxSupportedTransactionVersion\":1}]}"
  [ -n "$RATE" ] && refused=$((refused+1))
  sleep 0.1
done
note "30 reads at 10/s: $refused refused — an observation, not a verdict; only running the lane proves the rate"

echo
total=$((pass+fail+unknown))
if [ "$fail" -gt 0 ]; then
  echo "NOT USABLE — $fail of $total requirements unmet"
  exit "$fail"
elif [ "$unknown" -gt 0 ]; then
  echo "INCONCLUSIVE — $unknown of $total could not be judged because the node was refusing for rate"
  echo "              nothing here says the node is unusable; run it again when the node is idle"
  exit 3
else
  echo "USABLE — $pass of $total requirements met"
  exit 0
fi
