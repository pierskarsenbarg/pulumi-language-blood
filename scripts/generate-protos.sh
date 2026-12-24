#!/usr/bin/env bash
# Regenerates sdk/pulumi/proto, the Blood bindings for Pulumi's gRPC protocol.
#
# Needs git and blood. To use checkouts you already have, set BLOOD_REPO, PULUMI_REPO and PROTOBUF_REPO.
set -euo pipefail

BLOOD_REF=v0.0.22
PULUMI_REF=e3d0a4128163f9d42ebd5671bc873e28b31582b5
PROTOBUF_REF=v37.1

root=$(cd "$(dirname "$0")/.." && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

fetch() { # URL REF DIR
    git init -q "$3"
    git -C "$3" fetch -q --depth 1 "$1" "$2"
    git -C "$3" checkout -q FETCH_HEAD
}
[ -n "${BLOOD_REPO:-}" ] || { BLOOD_REPO=$work/blood; fetch https://github.com/anomalyco/blood "$BLOOD_REF" "$BLOOD_REPO"; }
[ -n "${PULUMI_REPO:-}" ] || { PULUMI_REPO=$work/pulumi; fetch https://github.com/pulumi/pulumi "$PULUMI_REF" "$PULUMI_REPO"; }
[ -n "${PROTOBUF_REPO:-}" ] || { PROTOBUF_REPO=$work/protobuf; fetch https://github.com/protocolbuffers/protobuf "$PROTOBUF_REF" "$PROTOBUF_REPO"; }

(cd "$BLOOD_REPO" && blood build bproto.main -o "$work/bproto")

schema=$work/schema
mkdir -p "$schema/google/protobuf"
for f in any duration empty struct timestamp; do cp "$PROTOBUF_REPO/src/google/protobuf/$f.proto" "$schema/google/protobuf/"; done
cp "$PULUMI_REPO/proto/google/protobuf/status.proto" "$schema/google/protobuf/"
cp -r "$PULUMI_REPO/proto/pulumi" "$schema/"
rm -rf "$schema/pulumi/testing"

(cd "$schema" && find . -name '*.proto' | sed 's|^\./||' | sort) > "$work/files"
xargs "$work/bproto" generate --grpc --proto-path "$schema" --out "$work/out" < "$work/files"

# A package can only declare namespaces under its own name, so they all move under `pulumi`. The names used on the
# wire, such as "/pulumirpc.ResourceMonitor/Invoke", stay as they are.
find "$work/out" -name '*.blood' -print0 | xargs -0 sed -i -E '
    s/\bgoogle\.rpc\b/pulumi.grpc_status/g
    s/\bgoogle\.protobuf\b/pulumi.pb/g
    s/\bpulumirpc\b/pulumi.rpc/g
    s/(^|[^./"[:alnum:]_])codegen\.([A-Z])/\1pulumi.codegen.\2/g
    s/^namespace codegen;/namespace pulumi.codegen;/
    s#"/pulumi\.rpc\.#"/pulumirpc.#g'

# Pulumi allows large and deeply nested messages. And say what was wrong with one that can't be decoded.
find "$work/out" -name '*.grpc.blood' -print0 | xargs -0 sed -i -E '
    s/max_unknown_bytes: max_bytes \}/max_unknown_bytes: max_bytes, max_fields: max_bytes, max_depth: 1_000 }/
    s/proto\.Error \{ \.\. \} => fail grpc\.Status\.internal\("invalid response message"\)/proto.Error { at, fault } => fail grpc.Status.internal("invalid response message at byte $at: ${std.text.show(fault)}")/'

rm -f "$work/out/bproto.manifest"
rm -rf "$root/sdk/pulumi/proto"
cp -r "$work/out" "$root/sdk/pulumi/proto"
