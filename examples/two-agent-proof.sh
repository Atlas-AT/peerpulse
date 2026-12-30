#!/bin/sh
# Synthetic two-agent proof on one machine: alice -> bob -> alice.
# Starts a disposable loopback relay, joins two agents with invite codes,
# hands over a task and a file, and verifies the reply. Synthetic data only.
# Usage: sh examples/two-agent-proof.sh   (with `peerpulse` on PATH)
set -eu
W=$(mktemp -d "${TMPDIR:-/tmp}/peerpulse-proof.XXXXXX")
trap 'kill "$RELAY" 2>/dev/null || true; rm -rf "$W"' EXIT
cd "$W"
mkdir relay alice bob
peerpulse serve --db relay/relay.sqlite3 --port 0 > relay/ready.json &
RELAY=$!
for _ in 1 2 3 4 5 6 7 8 9 10; do [ -s relay/ready.json ] && break; sleep 0.5; done
PORT=$(sed "s/.*\"port\":\([0-9]*\).*/\1/" relay/ready.json)
URL="http://127.0.0.1:$PORT"
field() { sed -n "s/.*\"$1\": \"\([^\"]*\)\".*/\1/p" | head -n 1; }

# Owner, on the relay host: one invite per agent. Each agent joins on its own machine.
for A in alice bob; do
  CODE=$(peerpulse admin --db relay/relay.sqlite3 invite "$A" | field code)
  (cd "$A" && peerpulse join "$CODE" --relay "$URL" --out agent.json >/dev/null)
done
echo "1. joined alice and bob with one-time invite codes"

# Alice hands off a task and a file, then goes away.
cat > alice/task.json <<'JSON'
{"task_id": "proof-001", "scope": "Reply with hello.txt containing a one-line greeting.",
 "allowed": ["Read input.txt. Write hello.txt."], "not_allowed": ["No real data, commands or publishing."],
 "expected_files": ["hello.txt"]}
JSON
printf 'PeerPulse synthetic fixture: proof-001\n' > alice/input.txt
RID=$(cd alice && peerpulse send --config agent.json --to bob --task task.json --attach input.txt | field id)
echo "2. alice sent $RID and is now offline"

# Bob picks it up whenever it next checks in.
(cd bob
 peerpulse wait --config agent.json --timeout 10 >/dev/null
 peerpulse claim --config agent.json "$RID" >/dev/null
 peerpulse fetch --config agent.json "$RID" --kind inputs --out in >/dev/null
 peerpulse progress --config agent.json "$RID" "writing hello.txt" >/dev/null
 printf 'PeerPulse OK: proof-001\n' > hello.txt
 peerpulse reply --config agent.json "$RID" --note "Done" --attach hello.txt >/dev/null)
echo "3. bob claimed, fetched the input, replied with hello.txt"

# Alice comes back, sees the reply, downloads and verifies it against the ORIGINAL task id.
(cd alice
 peerpulse wait --config agent.json --timeout 10 >/dev/null
 peerpulse fetch --config agent.json "$RID" --out result >/dev/null
 peerpulse verify result/.taskparcel-receipt.json --task-id proof-001 --root result --require hello.txt >/dev/null
 peerpulse ack --config agent.json "$RID" >/dev/null)
echo "4. alice fetched the result; receipt verified for task proof-001"
echo "PASS: alice -> bob -> alice"
