#!/usr/bin/env bash
# Produce a self-contained Linux kit without installing or starting anything.
set -euo pipefail
cd "$(dirname "$0")/.."
dest=$(realpath -m "${1:?pass an output directory}")
waypost=$(realpath "${WAYPOST:-../waypost}")
mkdir -p "$dest"
temp=$(mktemp -d)
trap 'rm -rf "$temp"' EXIT
cp go.mod "$temp/build.mod"
cp go.sum "$temp/build.sum"
go mod edit -modfile="$temp/build.mod" -replace="github.com/nick-potts/waypost/go=$waypost/go"
go build -trimpath -modfile="$temp/build.mod" -o "$temp/" ./cmd/uc ./cmd/uncloudd
cargo build --manifest-path "$waypost/Cargo.toml" --locked --release --bin post
cp "${CARGO_TARGET_DIR:-$waypost/target}/release/post" "$temp/"
git rev-parse HEAD >"$temp/versions"
git -C "$waypost" rev-parse HEAD >>"$temp/versions"
cp scripts/{install,uninstall}.sh "$temp/"
(cd "$temp" && sha256sum uc uncloudd post install.sh uninstall.sh versions >SHA256SUMS)
tar -C "$temp" -czf "$dest/uncloud-linux-$(uname -m).tar.gz" uc uncloudd post install.sh uninstall.sh versions SHA256SUMS
