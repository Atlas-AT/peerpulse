#!/bin/sh
# Print the licences of Go and of every module compiled into the release binaries.
# Usage: scripts/notices.sh OS/ARCH...
set -eu
mods=$(for t in "$@"; do
  CGO_ENABLED=0 GOOS=${t%/*} GOARCH=${t#*/} go list -deps \
    -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}}|{{.Dir}}{{end}}{{end}}' ./cmd/peerpulse || exit 1
done)
[ -n "$mods" ] || { echo "notices: no modules found" >&2; exit 1; }
goroot=$(go env GOROOT)
[ -f "$goroot/LICENSE" ] || goroot=${goroot%/libexec} # Homebrew keeps it one folder up
echo "PeerPulse binaries include the software below, under these licences."
{ echo "Go standard library $(go env GOVERSION)|$goroot"; echo "$mods" | sort -u; } | while IFS='|' read -r name dir; do
  found=
  for f in "$dir"/LICEN* "$dir"/COPYING* "$dir"/NOTICE* "$dir"/PATENTS*; do
    [ -f "$f" ] || continue
    [ "${f##*/}" = PATENTS ] || found=1
    printf '\n==== %s: %s ====\n\n' "$name" "${f##*/}"
    cat "$f"
  done
  [ -n "$found" ] || { echo "notices: no licence file for $name" >&2; exit 1; }
done
