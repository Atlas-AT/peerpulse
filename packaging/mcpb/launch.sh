#!/bin/sh
# Start the binary for this computer. Windows runs its .exe directly.
case $(uname -s) in Darwin) os=darwin ;; Linux) os=linux ;; *) echo "peerpulse: unsupported system $(uname -s)" >&2; exit 1 ;; esac
case $(uname -m) in arm64 | aarch64) arch=arm64 ;; x86_64 | amd64) arch=amd64 ;; *) echo "peerpulse: unsupported processor $(uname -m)" >&2; exit 1 ;; esac
exec "$(dirname "$0")/peerpulse-$os-$arch" "$@"
