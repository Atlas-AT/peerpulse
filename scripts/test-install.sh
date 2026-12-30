#!/bin/sh
# Tests install.sh against a local file:// folder. Needs go, curl.
set -u
root=$(cd "$(dirname "$0")/.." && pwd)
tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
fail=0
check() { if [ "$2" = 0 ]; then echo "ok   $1"; else echo "FAIL $1"; fail=1; fi; }

case $(uname -s) in Darwin) os=darwin ;; *) os=linux ;; esac
case $(uname -m) in arm64|aarch64) arch=arm64 ;; *) arch=amd64 ;; esac
asset=peerpulse-$os-$arch
mkdir "$tmp/rel"
(cd "$root" && CGO_ENABLED=0 go build -ldflags "-X github.com/atlas-at/peerpulse/internal/relay.Version=9.9.9-test" -o "$tmp/rel/$asset" ./cmd/peerpulse) || exit 1
sums() { (cd "$tmp/rel" && if command -v sha256sum >/dev/null; then sha256sum "$asset"; else shasum -a 256 "$asset"; fi >SHA256SUMS); }
sums

# 1. good install
out=$(PEERPULSE_BASE_URL="file://$tmp/rel" sh "$root/install.sh" --dest "$tmp/out" 2>&1); rc=$?
check "install exits 0" $rc
[ "$("$tmp/out/peerpulse" --version 2>&1)" = "peerpulse 9.9.9-test" ]; check "--version prints the version" $?
if [ "$os" = darwin ]; then
  xattr "$tmp/out/peerpulse" 2>/dev/null | grep -q com.apple.quarantine; [ $? -ne 0 ]; check "no quarantine attribute" $?
fi
[ -z "$(ls -A "$tmp/out" | grep -v '^peerpulse$')" ]; check "dest holds only the binary" $?

# 2. tampered binary
printf x >>"$tmp/rel/$asset"
out=$(PEERPULSE_BASE_URL="file://$tmp/rel" sh "$root/install.sh" --dest "$tmp/out2" 2>&1); rc=$?
[ $rc -ne 0 ]; check "tampered: non-zero exit" $?
echo "$out" | grep -q checksum; check "tampered: message mentions checksum" $?
[ ! -e "$tmp/out2/peerpulse" ]; check "tampered: nothing installed" $?

# 3. missing SHA256SUMS and missing line are failures
sums; rm "$tmp/rel/SHA256SUMS"
PEERPULSE_BASE_URL="file://$tmp/rel" sh "$root/install.sh" --dest "$tmp/out3" >/dev/null 2>&1
[ $? -ne 0 ] && [ ! -e "$tmp/out3/peerpulse" ]; check "missing SHA256SUMS fails" $?
echo "0000  other-file" >"$tmp/rel/SHA256SUMS"
PEERPULSE_BASE_URL="file://$tmp/rel" sh "$root/install.sh" --dest "$tmp/out3" >/dev/null 2>&1
[ $? -ne 0 ] && [ ! -e "$tmp/out3/peerpulse" ]; check "missing asset line fails" $?

# 4. unsupported systems via a uname shim
mkdir "$tmp/shim"
shim() { printf '#!/bin/sh\ncase "$1" in -s) echo %s;; -m) echo %s;; esac\n' "$1" "$2" >"$tmp/shim/uname"; chmod +x "$tmp/shim/uname"; }
shim Plan9 mips
out=$(PATH="$tmp/shim:$PATH" PEERPULSE_BASE_URL="file://$tmp/rel" sh "$root/install.sh" --dest "$tmp/out4" 2>&1); rc=$?
[ $rc -ne 0 ]; check "unsupported: non-zero exit" $?
echo "$out" | grep -q "No PeerPulse build for this system"; check "unsupported: message" $?
shim MINGW64_NT-10.0 x86_64
out=$(PATH="$tmp/shim:$PATH" sh "$root/install.sh" --dest "$tmp/out4" 2>&1); rc=$?
[ $rc -ne 0 ] && echo "$out" | grep -q "releases"; check "windows-like: points at releases page" $?
[ ! -e "$tmp/out4" ]; check "unsupported: dest untouched" $?

# 5. a directory where the binary should go is a failure, not a false success
sums; mkdir -p "$tmp/out5/peerpulse"
out=$(PEERPULSE_BASE_URL="file://$tmp/rel" sh "$root/install.sh" --dest "$tmp/out5" 2>&1); rc=$?
[ $rc -ne 0 ] && echo "$out" | grep -q "is a directory"; check "dest/peerpulse is a directory: fails" $?
[ -z "$(ls -A "$tmp/out5/peerpulse")" ] && [ -z "$(ls -A "$tmp/out5" | grep -v '^peerpulse$')" ]; check "directory: nothing staged or left behind" $?

# 6. works with HOME unset when --dest is given
env -u HOME PEERPULSE_BASE_URL="file://$tmp/rel" sh "$root/install.sh" --dest "$tmp/out6" >/dev/null 2>&1
[ $? -eq 0 ] && [ -x "$tmp/out6/peerpulse" ]; check "HOME unset with --dest installs" $?

# 7. a cut-off pipe never installs: every line-boundary prefix leaves dest empty
n=$(wc -l <"$root/install.sh"); i=1; bad=0
while [ $i -lt "$n" ]; do
  head -n $i "$root/install.sh" | PEERPULSE_BASE_URL="file://$tmp/rel" sh -s -- --dest "$tmp/out7" >/dev/null 2>&1
  [ ! -e "$tmp/out7/peerpulse" ] || { bad=1; echo "  prefix of $i lines installed"; break; }
  i=$((i+1))
done
[ $bad = 0 ]; check "cut-off script installs nothing" $?

# 8. --version TAG downloads from that release; PEERPULSE_BASE_URL still wins.
# A curl shim records each URL and serves the file from the local folder.
real_curl=$(command -v curl)
mkdir "$tmp/curlshim"
printf '#!/bin/sh\necho "$4" >>"%s"\nexec "%s" -fsSL -o "$3" "file://%s/${4##*/}"\n' "$tmp/urls" "$real_curl" "$tmp/rel" >"$tmp/curlshim/curl"
chmod +x "$tmp/curlshim/curl"
PATH="$tmp/curlshim:$PATH" sh "$root/install.sh" --version v0.5.0-rc.1 --dest "$tmp/out8" >/dev/null 2>&1; rc=$?
[ $rc -eq 0 ] && [ -x "$tmp/out8/peerpulse" ]; check "--version installs" $?
grep -qx "https://github.com/atlas-at/peerpulse/releases/download/v0.5.0-rc.1/$asset" "$tmp/urls"; check "--version uses that release's URL" $?
rm -f "$tmp/urls"
PATH="$tmp/curlshim:$PATH" PEERPULSE_BASE_URL="file://$tmp/rel" sh "$root/install.sh" --version v0.5.0-rc.1 --dest "$tmp/out9" >/dev/null 2>&1
[ $? -eq 0 ] && grep -qx "file://$tmp/rel/$asset" "$tmp/urls"; check "PEERPULSE_BASE_URL wins over --version" $?
sh "$root/install.sh" --version >/dev/null 2>&1; [ $? -eq 2 ]; check "--version without a tag is a usage error" $?

exit $fail
