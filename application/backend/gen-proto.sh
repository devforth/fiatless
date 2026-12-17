#!/bin/bash
# Regenerates internal/proto/tron from the proto/tron submodule.
#
# proto/tron is tronprotocol/protocol, vendored as a git submodule and pinned
# to a release tag, so nothing in it is edited here. After a fresh clone:
#   git submodule update --init application/backend/proto/tron
# To move to a newer release:
#   git -C proto/tron fetch --tags
#   git -C proto/tron checkout 'GreatVoyage-vX.Y.Z(Name)'
#   ./gen-proto.sh && git add proto/tron internal/proto/tron
# Then read the diff: a field number or type that changed is a wire change and
# needs more than a rebuild.
#
# The checked-in files come from protoc 36.1, protoc-gen-go v1.36.12 and
# protoc-gen-go-grpc 1.6.2. protoc-gen-go is held to the SAME version as the
# google.golang.org/protobuf runtime in go.mod, because that pair has to
# agree; the previous pin (v1.32.0 / 1.0.0) emitted stubs declaring
# SupportPackageIsVersion7 against a grpc 1.83 runtime, which is the skew
# worth avoiding. Install:
#   go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.12
#   go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@v1.6.2
#   protoc: https://github.com/protocolbuffers/protobuf/releases (v36.1)
# When go.mod's protobuf runtime moves, move protoc-gen-go with it, regenerate
# and record the new versions here.
#
# Every core proto maps onto the one Go package internal/proto/tron/core, and
# module=$MODULE places each output at its import path, so nothing is moved
# or edited after generation.
set -euo pipefail
cd "$(dirname "$0")"

if [ ! -f proto/tron/api/api.proto ]; then
  echo "proto/tron is empty; run: git submodule update --init $(pwd)/proto/tron" >&2
  exit 1
fi

MODULE=github.com/devforth/fiatless/application/backend
CORE=$MODULE/internal/proto/tron/core
API=$MODULE/internal/proto/tron/api

# Enumerated rather than globbed. Upstream also ships api/zksnark.proto and
# core/TronInventoryItems.proto, which no proto here imports and no Go here
# uses; generating them would add packages nothing calls. Everything else
# upstream carries IS generated, including every core/contract proto, because
# chainsync/tron resolves unmodelled contract types by name through
# protoregistry: a contract type absent from the registry turns any
# transaction carrying it into a decode error, and one decode error freezes
# the chain.
FILES=(
  core/Tron.proto
  core/Discover.proto
  core/contract/account_contract.proto
  core/contract/asset_issue_contract.proto
  core/contract/balance_contract.proto
  core/contract/common.proto
  core/contract/exchange_contract.proto
  core/contract/market_contract.proto
  core/contract/proposal_contract.proto
  core/contract/shield_contract.proto
  core/contract/smart_contract.proto
  core/contract/storage_contract.proto
  core/contract/vote_asset_contract.proto
  core/contract/witness_contract.proto
  api/api.proto
)

MAPPINGS=()
SOURCES=()
for f in "${FILES[@]}"; do
  case "$f" in
    api/*) pkg=$API ;;
    *) pkg=$CORE ;;
  esac
  MAPPINGS+=(--go_opt=M"$f"="$pkg" --go-grpc_opt=M"$f"="$pkg")
  SOURCES+=("./proto/tron/$f")
done

protoc -I=./proto/tron \
  --go_out=. --go_opt=module="$MODULE" \
  --go-grpc_out=. --go-grpc_opt=module="$MODULE" \
  "${MAPPINGS[@]}" \
  "${SOURCES[@]}"
