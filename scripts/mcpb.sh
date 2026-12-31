#!/bin/sh
# Pack the binaries in dist/ into dist/peerpulse-mcp.mcpb, one bundle for macOS, Linux and Windows.
# Usage: scripts/mcpb.sh VERSION   (after the binaries and THIRD_PARTY_NOTICES.txt are in dist/)
set -eu
cd "$(dirname "$0")/.."
B=$(mktemp -d)
trap 'rm -rf "$B"' EXIT
mkdir "$B/server"
cp dist/peerpulse-darwin-* dist/peerpulse-linux-* dist/peerpulse-windows-amd64.exe "$B/server/"
cp LICENSE-MIT LICENSE-APACHE NOTICE dist/THIRD_PARTY_NOTICES.txt "$B/"
cp packaging/mcpb/launch.sh "$B/server/peerpulse"
chmod 755 "$B"/server/*
sed "s/@VERSION@/$1/" packaging/mcpb/manifest.json > "$B/manifest.json"
find "$B" -exec touch -t 202601010000 {} +
rm -f dist/peerpulse-mcp.mcpb
OUT="$PWD/dist/peerpulse-mcp.mcpb"
(cd "$B" && find . -type f | LC_ALL=C sort | zip -qX "$OUT" -@)
