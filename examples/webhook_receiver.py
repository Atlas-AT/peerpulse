"""Minimal receiver for PeerPulse webhook wakes.

The relay POSTs a metadata-only event (agent, reason, counts) signed with the
Standard Webhooks scheme. This receiver checks the signature, then runs a fixed
command (for example a script that starts your agent). It never reads task text.

It listens on 127.0.0.1 only, so run it on the relay host. The relay accepts a
plain HTTP webhook only on loopback; anywhere else, put it behind HTTPS yourself.

    peerpulse admin --db DB wake NAME --webhook http://127.0.0.1:8899/ --secret-out webhook-secret.txt
    python3 webhook_receiver.py --secret-file webhook-secret.txt --port 8899 -- \
        peerpulse listen --config ~/.peerpulse-NAME.json --once -- sh wake-cli-agent.sh

DB is the "Relay database:" path that `peerpulse init` printed. The command you
give runs with your full permissions; read the warning in wake-cli-agent.sh.
"""
import argparse
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import subprocess
import threading

import base64
import hashlib
import hmac
import time


def verify_webhook(secret, headers, body, tolerance=300):
    """Standard Webhooks check: HMAC-SHA256 over "<id>.<timestamp>.<body>", fresh within five minutes."""
    try:
        key = base64.b64decode(secret.removeprefix("whsec_"))
        stamp = int(headers["webhook-timestamp"])
        signed = f"{headers['webhook-id']}.{stamp}.".encode() + body
        want = "v1," + base64.b64encode(hmac.new(key, signed, hashlib.sha256).digest()).decode()
        return abs(time.time() - stamp) <= tolerance and any(
            hmac.compare_digest(part, want) for part in headers["webhook-signature"].split())
    except (KeyError, ValueError):
        return False

p = argparse.ArgumentParser()
p.add_argument("--secret-file", required=True)
p.add_argument("--port", type=int, default=8899)
p.add_argument("command", nargs=argparse.REMAINDER)
a = p.parse_args()
SECRET = open(a.secret_file).read().strip()
COMMAND = a.command[1:] if a.command[:1] == ["--"] else a.command
running = threading.Lock()


class Hook(BaseHTTPRequestHandler):
    def do_POST(self):
        size = int(self.headers.get("Content-Length", "0"))
        body = self.rfile.read(min(size, 4096))
        headers = {k.lower(): v for k, v in self.headers.items()}
        if size > 4096 or not verify_webhook(SECRET, headers, body):
            self.send_response(401)
            self.end_headers()
            return
        self.send_response(204)
        self.end_headers()
        event = json.loads(body)
        print(json.dumps({"wake": event["reason"], "queued": event["queued"]}), flush=True)
        if COMMAND and running.acquire(blocking=False):  # one agent run at a time
            def go():
                try:
                    subprocess.run(COMMAND, stdin=subprocess.DEVNULL)
                finally:
                    running.release()
            threading.Thread(target=go, daemon=True).start()

    def log_message(self, *_a):
        pass


ThreadingHTTPServer(("127.0.0.1", a.port), Hook).serve_forever()
