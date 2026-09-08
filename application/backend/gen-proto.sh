#!/bin/bash
# Regenerates pkg/proto/tron from proto/tron.
#
# The checked-in files come from protoc 3.21.12, protoc-gen-go v1.32.0 and
# protoc-gen-go-grpc 1.0.0; a newer generator rewrites every file. Pin them:
#   go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.32.0
#   go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@v1.0.0
#
# Every core proto maps onto the one Go package pkg/proto/tron/core, and
# module=fiatless places each output at its import path, so nothing is moved
# or edited after generation.
set -euo pipefail
cd "$(dirname "$0")"

CORE=fiatless/pkg/proto/tron/core
API=fiatless/pkg/proto/tron/api

MAPPINGS=(--go_opt=Mapi/api.proto=$API --go-grpc_opt=Mapi/api.proto=$API)
for f in proto/tron/core/*.proto proto/tron/core/contract/*.proto; do
  MAPPINGS+=(--go_opt=M${f#proto/tron/}=$CORE --go-grpc_opt=M${f#proto/tron/}=$CORE)
done

protoc -I=./proto/tron -I=./proto/googleapis \
  --go_out=. --go_opt=module=fiatless \
  --go-grpc_out=. --go-grpc_opt=module=fiatless \
  "${MAPPINGS[@]}" \
  ./proto/tron/core/*.proto ./proto/tron/core/contract/*.proto ./proto/tron/api/*.proto
