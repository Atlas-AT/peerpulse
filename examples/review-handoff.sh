#!/bin/sh
# A code review handoff on one machine: alice sends a diff, bob must return review.md.
# The relay, the refusal and the receipt are real. The review text is scripted: no AI model runs.
# Usage: sh examples/review-handoff.sh   (with `peerpulse` on PATH)
set -eu
RELAY=
W=$(mktemp -d "${TMPDIR:-/tmp}/peerpulse-review.XXXXXX")
trap '[ -z "$RELAY" ] || kill "$RELAY" 2>/dev/null || true; rm -rf "$W"' EXIT
cd "$W"
mkdir relay alice bob
peerpulse serve --db relay/relay.sqlite3 --port 0 > relay/ready.json &
RELAY=$!
for _ in 1 2 3 4 5 6 7 8 9 10; do [ -s relay/ready.json ] && break; sleep 0.5; done
URL="http://127.0.0.1:$(sed 's/.*"port":\([0-9]*\).*/\1/' relay/ready.json)"
field() { sed -n "s/.*\"$1\": \"\([^\"]*\)\".*/\1/p" | head -n 1; }
for A in alice bob; do
  CODE=$(peerpulse admin --db relay/relay.sqlite3 invite "$A" | field code)
  (cd "$A" && peerpulse join "$CODE" --relay "$URL" --out agent.json >/dev/null)
done
cat > alice/task.json <<'JSON'
{"task_id": "review-login-fix",
 "scope": "Review change.diff for security problems. Write what you find in review.md.",
 "allowed": ["Read change.diff. Write review.md."], "not_allowed": ["Do not change the code."],
 "expected_files": ["review.md"]}
JSON
cat > alice/change.diff <<'DIFF'
--- a/login.go
+++ b/login.go
@@ -8 +8 @@
-	if subtle.ConstantTimeCompare(got, want) == 1 {
+	if string(got) == string(want) {
DIFF

cd "$W/alice"
echo 'alice$ peerpulse send --to bob --task task.json --attach change.diff'
ID=$(peerpulse send --config agent.json --to bob --task task.json --attach change.diff | field id)
echo "  sent. The task says: review.md must come back."

cd "$W/bob"
peerpulse wait --config agent.json --timeout 10 >/dev/null
peerpulse claim --config agent.json "$ID" >/dev/null
peerpulse fetch --config agent.json "$ID" --kind inputs --out in >/dev/null
echo 'bob$ peerpulse reply ID --note "Looks good"'
if OUT=$(peerpulse reply --config agent.json "$ID" --note "Looks good" 2>&1); then
  echo "FAIL: the relay accepted a reply without review.md" >&2
  exit 1
fi
case "$OUT" in *"Result files do not match the task."*) ;; *) echo "FAIL: $OUT" >&2; exit 1 ;; esac
echo "  $OUT"
printf 'Blocker: == on a secret leaks timing.\nKeep subtle.ConstantTimeCompare.\n' > review.md
echo 'bob$ peerpulse reply ID --note "One blocker" --attach review.md'
STATE=$(peerpulse reply --config agent.json "$ID" --note "One blocker" --attach review.md | field state)
echo "  $STATE"

cd "$W/alice"
peerpulse wait --config agent.json --timeout 10 >/dev/null
echo 'alice$ peerpulse fetch ID --out result && cat result/review.md'
peerpulse fetch --config agent.json "$ID" --out result >/dev/null
sed 's/^/  /' result/review.md
echo 'alice$ peerpulse verify result/.taskparcel-receipt.json ...'
STATUS=$(peerpulse verify result/.taskparcel-receipt.json --task-id review-login-fix --root result --require review.md | field status)
[ "$STATUS" = verified ] || { echo "FAIL: receipt $STATUS" >&2; exit 1; }
echo "  $STATUS: review.md, for task review-login-fix"
