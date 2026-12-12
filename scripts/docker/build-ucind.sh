#!/usr/bin/env bash
# Build for the local Linux host. Keep both source trees out of the Docker context.
set -euo pipefail
cd "$(dirname "$0")/../.."
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
context="$work/context"
mkdir -p "$context/runtime"
scripts/build-linux.sh "$work"
tar -C "$context" -xzf "$work/uncloud-linux-$(uname -m).tar.gz" uncloudd post
cp scripts/docker/entrypoint.sh "$context/"

# Preserve the interpreter and library paths used by the host binaries.
ldd "$context/uncloudd" "$context/post" |
    awk '/=> \// {print $3} /^[[:space:]]+\// {print $1}' |
    sort -u | xargs -r cp -L --parents -t "$context/runtime"

docker build -f Dockerfile -t "${1:?pass an image tag}" "$context"
