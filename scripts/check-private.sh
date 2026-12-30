#!/bin/sh
# Fails if tracked files contain private-looking details. Exit 0 = clean.
set -u
cd "$(git rev-parse --show-toplevel)" || exit 1
bad=0
scan() { # $1 label, $2 extended regex, $3 optional regex of allowed matches
  hits=$(git ls-files -z -- . ':!scripts/check-private.sh' ':!go.sum' ':!*.whl' |
    xargs -0 grep -InoE -e "$2" 2>/dev/null)
  [ -n "${3:-}" ] && hits=$(printf '%s\n' "$hits" | grep -vE -e "$3")
  if [ -n "$hits" ]; then echo "private check: $1"; printf '%s\n' "$hits"; bad=1; fi
}
scan "tailnet hostname" '[a-z0-9-]+\.ts\.net' ':your-tailnet\.ts\.net$'
scan "tailnet IP (100.64.0.0/10)" '(^|[^0-9.])100\.(6[4-9]|[7-9][0-9]|1[01][0-9]|12[0-7])\.[0-9]{1,3}\.[0-9]{1,3}' '100\.(64\.0\.0|100\.100\.100)$'
scan "email address" '[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)*\.[A-Za-z]{2,}' ':noreply@|@example\.(com|org|net)$|\.example$|@[A-Za-z0-9.-]+\.invalid$'
scan "64-hex string" '(^|[^0-9a-f])[0-9a-f]{64}([^0-9a-f]|$)' '(^|/)SHA256SUMS:|_test\.go:|^conformance/'
# Archives: grep skips binary files, so scan the members of tracked wheels and zips.
# Split the path list on newlines only, so paths with spaces or non-ASCII names are kept whole.
archives=$(git -c core.quotePath=off ls-files -- ':(icase)*.whl' ':(icase)*.zip')
nl='
'
if [ -n "$archives" ] && ! command -v unzip >/dev/null 2>&1; then
  echo "private check: unzip not found, archives not scanned"
fi
# Optional local denylist (real name, hosts, private agent names), one word per line, matched
# anywhere (also inside identifiers). It lives outside the tracked tree, so the words are never committed.
words="$(git rev-parse --git-path info/private-words)"
wordlist=""
if [ -s "$words" ]; then
  wordlist=$(mktemp) || exit 1
  trap 'rm -f "$wordlist"' EXIT
  tr -d '\r' < "$words" | sed '/^[[:space:]]*$/d' > "$wordlist"
  echo "private check: local denylist loaded ($(wc -l < "$wordlist" | tr -d ' ') words)"
  hits=$(git ls-files -z -- . ':!scripts/check-private.sh' | xargs -0 grep -IinF -f "$wordlist" 2>/dev/null | cut -d: -f1,2)
  if [ -n "$hits" ]; then echo "private check: local denylist words at"; printf '%s\n' "$hits"; bad=1; fi
fi
set -f; oldifs=$IFS; IFS=$nl
for a in $archives; do
  command -v unzip >/dev/null 2>&1 || break
  if ! unzip -tq "$a" >/dev/null 2>&1; then echo "private check: cannot read archive $a"; bad=1; continue; fi
  for re in '[a-z0-9-]+\.ts\.net' '[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)*\.[A-Za-z]{2,}'; do
    hits=$(unzip -p "$a" | grep -aoE -e "$re" | grep -vE -e 'your-tailnet\.ts\.net|noreply@|@example\.(com|org|net)')
    if [ -n "$hits" ]; then echo "private check: inside $a"; printf '%s\n' "$hits"; bad=1; fi
  done
  if [ -n "$wordlist" ] && unzip -p "$a" | grep -aiqF -f "$wordlist"; then
    echo "private check: local denylist word inside $a"; bad=1
  fi
done
IFS=$oldifs; set +f
# Process material must never be tracked.
hits=$(git ls-files | grep -E '(^|/)\.superpowers/|(^|/)docs/superpowers/')
if [ -n "$hits" ]; then echo "private check: tracked process files"; printf '%s\n' "$hits"; bad=1; fi
exit $bad
