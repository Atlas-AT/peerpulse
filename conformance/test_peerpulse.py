"""Black-box conformance tests: drive the peerpulse binary named by $PEERPULSE_BIN
against a real relay process on loopback. Synthetic data only.

    go build -o bin/peerpulse ./cmd/peerpulse
    PEERPULSE_BIN=$PWD/bin/peerpulse python3 -m unittest discover -s conformance -v

The TaskParcel 0.2 compatibility tests run when `taskparcel` is installed next to
the Python interpreter (conformance/vendor has the wheel); otherwise they skip.
"""
import base64
import hashlib
import hmac
from http.server import BaseHTTPRequestHandler, HTTPServer
import json
import os
from pathlib import Path
import re
import shutil
import sqlite3
import subprocess
import sys
import tempfile
import threading
import time
import unittest

from urllib.request import ProxyHandler, Request, build_opener

BIN = os.environ.get("PEERPULSE_BIN") or shutil.which("peerpulse")
if not BIN:
    raise SystemExit("Set PEERPULSE_BIN to the peerpulse binary under test.")
TASKPARCEL = shutil.which("taskparcel", path=str(Path(sys.executable).parent))

TASK = {"task_id": "brief-001", "scope": "Summarize input.txt into summary.txt.",
        "allowed": ["Read input.txt. Write summary.txt."], "not_allowed": ["No real data or publishing."],
        "expected_files": ["summary.txt"]}


def run(*argv, expect=0, env=None):
    p = subprocess.run([BIN, *map(str, argv)], capture_output=True, text=True, timeout=120, env=env)
    if p.returncode != expect:
        raise AssertionError(f"peerpulse {' '.join(map(str, argv))} -> {p.returncode}: {p.stderr}")
    return json.loads(p.stdout) if p.stdout.strip() else p.stderr


def get(url, endpoint, token):
    req = Request(url + endpoint, headers={"Authorization": "Bearer " + token})
    with build_opener(ProxyHandler({})).open(req, timeout=40) as response:
        return json.loads(response.read())


def post(url, endpoint, payload, token=None):
    headers = {"Content-Type": "application/json"} | ({"Authorization": "Bearer " + token} if token else {})
    req = Request(url + endpoint, data=json.dumps(payload).encode(), headers=headers)
    with build_opener(ProxyHandler({})).open(req, timeout=40) as response:
        return json.loads(response.read())


def verify_webhook(secret, headers, body, tolerance=300):
    """Standard Webhooks check, written independently of the implementation under test."""
    try:
        key = base64.b64decode(secret.removeprefix("whsec_"))
        stamp = int(headers["webhook-timestamp"])
        signed = f"{headers['webhook-id']}.{stamp}.".encode() + body
        want = base64.b64encode(hmac.new(key, signed, hashlib.sha256).digest()).decode()
        return abs(time.time() - stamp) <= tolerance and any(
            hmac.compare_digest(part, "v1," + want) for part in headers["webhook-signature"].split())
    except (KeyError, ValueError):
        return False


class RelayCase(unittest.TestCase):
    lease = 1800
    wake_debounce = 10

    def setUp(self):
        # Each cleanup is registered as its resource is made: unittest skips tearDown when setUp
        # raises or skips, but always runs cleanups.
        self.dir = Path(tempfile.mkdtemp(prefix="peerpulse-test-"))
        self.addCleanup(shutil.rmtree, self.dir)
        self.db = self.dir / "relay.sqlite3"
        self.proc = subprocess.Popen(
            [BIN, "serve", "--db", str(self.db), "--port", "0", "--lease", str(self.lease),
             "--wake-debounce", str(self.wake_debounce)],
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        self.addCleanup(self.stop_relay)
        self.port = json.loads(self.proc.stdout.readline())["port"]
        self.url = f"http://127.0.0.1:{self.port}"

    def stop_relay(self):
        self.proc.terminate()
        self.proc.wait(10)
        self.proc.stdout.close()
        self.proc.stderr.close()

    def join(self, name):
        code = run("admin", "--db", self.db, "invite", name)["code"]
        home = self.dir / name
        home.mkdir()
        config = home / "agent.json"
        joined = run("join", code, "--relay", self.url, "--out", config)
        self.assertEqual(joined["agent"], name)
        self.assertEqual(oct(config.stat().st_mode & 0o777), "0o600")
        return config

    def task_file(self, task=TASK, name="task.json"):
        path = self.dir / name
        path.write_text(json.dumps(task))
        return path


class HandoffTest(RelayCase):
    def test_alice_bob_alice_round_trip(self):
        alice, bob = self.join("alice"), self.join("bob")
        (self.dir / "alice" / "input.txt").write_bytes(b"PeerPulse synthetic brief.\n")
        sent = run("send", "--config", alice, "--to", "bob", "--task", self.task_file(),
                   "--root", self.dir / "alice", "--attach", "input.txt")
        rid = sent["id"]
        self.assertEqual(sent["state"], "queued")
        # Alice retries after a lost answer: same request, nothing new queued.
        again = run("send", "--config", alice, "--to", "bob", "--task", self.task_file(),
                    "--root", self.dir / "alice", "--attach", "input.txt")
        self.assertEqual((again["id"], again["reused"]), (rid, True))

        # Alice is now "offline". Bob wakes on its own schedule.
        waited = run("wait", "--config", bob, "--timeout", 5)
        self.assertEqual([t["id"] for t in waited["tasks"]], [rid])
        run("fetch", "--config", bob, rid, "--kind", "inputs", "--out", self.dir / "x", expect=1)  # claim first
        claimed = run("claim", "--config", bob, rid)
        self.assertEqual(claimed["state"], "claimed")
        run("fetch", "--config", bob, rid, "--kind", "inputs", "--out", self.dir / "bob" / "in")
        self.assertEqual((self.dir / "bob" / "in" / "input.txt").read_bytes(), b"PeerPulse synthetic brief.\n")
        run("progress", "--config", bob, rid, "reading the brief")
        self.assertEqual(run("status", "--config", alice, rid)["progress"]["note"], "reading the brief")
        (self.dir / "bob" / "summary.txt").write_bytes(b"Synthetic summary.\n")
        run("reply", "--config", bob, rid, "--note", "Done", "--root", self.dir / "bob", "--attach", "summary.txt")

        # Alice comes back: the reply is waiting, unseen, until acknowledged.
        back = run("wait", "--config", alice, "--timeout", 5)
        self.assertEqual([(t["id"], t["reply_status"]) for t in back["replies"]], [(rid, "answered")])
        out = self.dir / "alice" / "result"
        run("fetch", "--config", alice, rid, "--out", out)
        receipt = out / ".taskparcel-receipt.json"
        self.assertEqual(run("verify", receipt, "--task-id", "brief-001", "--root", out, "--require", "summary.txt")["status"], "verified")
        run("verify", receipt, "--task-id", "other-task", "--root", out, expect=1)
        (out / "summary.txt").write_bytes(b"Synthetic summary!\n")
        run("verify", receipt, "--task-id", "brief-001", "--root", out, expect=1)
        self.assertEqual(run("ack", "--config", alice, rid)["acknowledged"], 1)
        self.assertEqual(run("wait", "--config", alice, "--timeout", 0, expect=2)["replies"], [])

        events = [e["event"] for e in run("history", "--config", alice, "--request", rid)["events"]]
        self.assertEqual(events, ["sent", "claimed", "progress", "reply"])
        # Audit details never carry task or reply text.
        with sqlite3.connect(self.db) as c:
            details = " ".join(d for (d,) in c.execute("SELECT detail FROM events"))
        self.assertNotIn("brief", details)
        self.assertNotIn("reading", details)
        roster = {a["name"]: a for a in run("agents", "--config", alice)["agents"]}
        self.assertEqual(set(roster), {"alice", "bob"})
        self.assertTrue(roster["alice"]["self"])

    def test_roles_and_identity(self):
        alice, bob = self.join("alice"), self.join("bob")
        mallory = self.join("mallory")
        (self.dir / "alice" / "input.txt").write_bytes(b"x\n")
        rid = run("send", "--config", alice, "--to", "bob", "--task", self.task_file(),
                  "--root", self.dir / "alice", "--attach", "input.txt")["id"]
        run("status", "--config", mallory, rid, expect=1)       # not a party: 404
        run("claim", "--config", alice, rid, expect=1)           # sender can't claim
        run("send", "--config", alice, "--to", "alice", "--task", self.task_file(), expect=1)
        changed = dict(TASK, scope="Something else.")
        run("send", "--config", alice, "--to", "bob", "--task", self.task_file(changed, "t2.json"), expect=1)
        run("claim", "--config", bob, rid)
        (self.dir / "bob" / "wrong.txt").write_text("x")
        run("reply", "--config", bob, rid, "--note", "x", "--root", self.dir / "bob", "--attach", "wrong.txt", expect=1)
        run("admin", "--db", self.db, "remove", "mallory")
        run("doctor", "--config", mallory, expect=1)            # removed identity: 401

    def test_invite_codes_work_once(self):
        code = run("admin", "--db", self.db, "invite", "alice")["code"]
        run("join", code, "--relay", self.url, "--out", self.dir / "a.json")
        run("join", code, "--relay", self.url, "--out", self.dir / "b.json", expect=1)
        run("join", "AAAA-BBBB-CCCC", "--relay", self.url, "--out", self.dir / "c.json", expect=1)
        run("admin", "--db", self.db, "invite", "alice", expect=1)  # name taken

    def test_removed_name_is_never_reissued(self):
        alice, bob = self.join("alice"), self.join("bob")
        rid = run("send", "--config", alice, "--to", "bob", "--task", self.task_file())["id"]
        run("admin", "--db", self.db, "remove", "alice")
        run("admin", "--db", self.db, "invite", "alice", expect=1)
        old = self.dir / "old-relay.json"   # importing an old identity file cannot bring the name back either
        old.write_text(json.dumps({"agents": {"alice": "0" * 64}}))
        run("serve", "--db", self.db, "--port", "0", "--import-taskparcel", old, expect=1)
        self.assertEqual(run("status", "--config", bob, rid)["state"], "cancelled")

    def test_inputs_require_a_claim(self):
        alice, bob = self.join("alice"), self.join("bob")
        (self.dir / "alice" / "input.txt").write_text("x\n")
        rid = run("send", "--config", alice, "--to", "bob", "--task", self.task_file(),
                  "--root", self.dir / "alice", "--attach", "input.txt")["id"]
        run("cancel", "--config", alice, rid)
        run("fetch", "--config", bob, rid, "--kind", "inputs", "--out", self.dir / "in", expect=1)

    def test_poll_without_replies_still_waits(self):
        alice, bob = self.join("alice"), self.join("bob")
        rid = run("send", "--config", alice, "--to", "bob", "--task", self.task_file())["id"]
        run("claim", "--config", bob, rid)
        run("reply", "--config", bob, rid, "--note", "no", "--status", "declined")
        token = json.loads(alice.read_text())["token"]
        started = time.monotonic()
        data = get(self.url, "/v1/poll?wait=2&replies=0", token)
        self.assertEqual(data, {"tasks": [], "replies": []})
        self.assertGreaterEqual(time.monotonic() - started, 1.8)
        self.assertEqual(len(get(self.url, "/v1/poll?wait=2", token)["replies"]), 1)


class LifecycleTest(RelayCase):
    lease = 2

    def setUp(self):
        super().setUp()
        self.alice, self.bob = self.join("alice"), self.join("bob")
        self.task = self.task_file(dict(TASK, expected_files=["summary.txt"]))

    def send(self, task=None):
        return run("send", "--config", self.alice, "--to", "bob", "--task", task or self.task)["id"]

    def test_silent_claim_is_requeued_and_progress_renews(self):
        rid = self.send()
        run("claim", "--config", self.bob, rid)
        for _ in range(3):  # progress keeps a live claim past several leases
            time.sleep(1)
            run("progress", "--config", self.bob, rid, "still working")
        self.assertEqual(run("status", "--config", self.alice, rid)["state"], "claimed")
        time.sleep(3)
        status = run("status", "--config", self.alice, rid)
        self.assertEqual((status["state"], status["attempt"]), ("queued", 1))
        self.assertNotIn("progress", status)
        run("reply", "--config", self.bob, rid, "--note", "late", "--status", "failed", expect=1)

    def test_question_answer_then_result(self):
        rid = self.send()
        run("claim", "--config", self.bob, rid)
        run("reply", "--config", self.bob, rid, "--status", "needs_input", "--note", "Which tone?")
        seen = run("wait", "--config", self.alice, "--timeout", 3)["replies"]
        self.assertEqual(seen[0]["reply_status"], "needs_input")
        self.assertEqual(seen[0]["exchanges"][0]["question"], "Which tone?")
        run("answer", "--config", self.bob, rid, "x", expect=1)  # only the sender answers
        self.assertEqual(run("answer", "--config", self.alice, rid, "Plain.")["state"], "queued")
        self.assertEqual(run("wait", "--config", self.alice, "--timeout", 0, expect=2)["replies"], [])
        again = run("claim", "--config", self.bob, rid)
        self.assertEqual(again["exchanges"][0]["answer"], "Plain.")
        for n in range(2):
            run("reply", "--config", self.bob, rid, "--status", "needs_input", "--note", f"q{n}")
            run("answer", "--config", self.alice, rid, f"a{n}")
            run("claim", "--config", self.bob, rid)
        run("reply", "--config", self.bob, rid, "--status", "needs_input", "--note", "q4", expect=1)
        run("reply", "--config", self.bob, rid, "--status", "declined", "--note", "Out of scope.")
        self.assertEqual(run("status", "--config", self.alice, rid)["reply_status"], "declined")
        run("fetch", "--config", self.alice, rid, "--out", self.dir / "none", expect=1)

    def test_cancel_and_expiry(self):
        rid = self.send()
        run("cancel", "--config", self.bob, rid, expect=1)
        self.assertEqual(run("cancel", "--config", self.alice, rid)["state"], "cancelled")
        run("claim", "--config", self.bob, rid, expect=1)
        rid2 = self.send(self.task_file(dict(TASK, task_id="brief-002"), "t2.json"))
        with sqlite3.connect(self.db) as c:
            c.execute("UPDATE pp_tasks SET expires_at=? WHERE id=?", (time.time() - 1, rid2))
        replies = run("wait", "--config", self.alice, "--timeout", 3)["replies"]
        self.assertEqual([(t["id"], t["state"]) for t in replies], [(rid2, "expired")])

    def test_group_send(self):
        scout = self.join("scout")
        result = run("send", "--config", self.alice, "--to", "bob,scout", "--task", self.task)
        group = result["group"]
        self.assertEqual(len({r["id"] for r in result["requests"]}), 2)
        members = run("group", "--config", self.alice, group)["members"]
        self.assertEqual(sorted(m["recipient"] for m in members), ["bob", "scout"])
        self.assertEqual(len(run("inbox", "--config", scout)["tasks"]), 1)
        run("group", "--config", self.bob, group, expect=1)  # only the sender sees a group


class WakeTest(RelayCase):
    wake_debounce = 1

    def test_signed_metadata_only_webhook(self):
        received = []

        class Hook(BaseHTTPRequestHandler):
            def do_POST(self):
                body = self.rfile.read(int(self.headers["Content-Length"]))
                received.append(({k.lower(): v for k, v in self.headers.items()}, body))
                self.send_response(204)
                self.end_headers()

            def log_message(self, *_a):
                pass

        hook = HTTPServer(("127.0.0.1", 0), Hook)
        threading.Thread(target=hook.serve_forever, daemon=True).start()
        try:
            alice, bob = self.join("alice"), self.join("bob")
            secret_file = self.dir / "secret.txt"
            run("admin", "--db", self.db, "wake", "bob", "--webhook",
                f"http://127.0.0.1:{hook.server_port}/wake", "--secret-out", secret_file)
            secret = secret_file.read_text().strip()
            run("send", "--config", alice, "--to", "bob", "--task", self.task_file())
            for _ in range(50):
                if received:
                    break
                time.sleep(0.1)
            headers, body = received[0]
            self.assertTrue(verify_webhook(secret, headers, body))
            self.assertFalse(verify_webhook(secret, headers, body + b" "))
            event = json.loads(body)
            self.assertEqual((event["agent"], event["reason"], event["queued"]), ("bob", "task", 1))
            self.assertNotIn("Summarize", body.decode())
            self.assertEqual(run("doctor", "--config", bob)["wake"], "webhook")
            # A second task inside the debounce window still produces a (trailing) wake.
            run("send", "--config", alice, "--to", "bob", "--task", self.task_file(dict(TASK, task_id="brief-002"), "t2.json"))
            for _ in range(50):
                if len(received) > 1:
                    break
                time.sleep(0.1)
            self.assertEqual(len(received), 2)
            self.assertEqual(json.loads(received[1][1])["queued"], 2)
        finally:
            hook.shutdown()
            hook.server_close()

    def test_listener_runs_fixed_command_with_ids_only(self):
        alice, bob = self.join("alice"), self.join("bob")
        rid = run("send", "--config", alice, "--to", "bob", "--task", self.task_file())["id"]
        log = self.dir / "wake.log"
        script = self.dir / "agent.py"
        script.write_text("import os, json\nopen(os.environ['LOG'], 'a').write(json.dumps({k: os.environ[k] for k in "
                          "('PEERPULSE_EVENT','PEERPULSE_REQUEST_ID','PEERPULSE_TASK_ID','PEERPULSE_FROM')}) + '\\n')\n")
        env = os.environ | {"LOG": str(log)}
        proc = subprocess.run([BIN, "listen", "--config", str(bob), "--once",
                               "--", sys.executable, str(script)], env=env, capture_output=True, text=True, timeout=60)
        self.assertEqual(proc.returncode, 0, proc.stderr)
        woke = json.loads(log.read_text())
        self.assertEqual(woke, {"PEERPULSE_EVENT": "task", "PEERPULSE_REQUEST_ID": rid,
                                "PEERPULSE_TASK_ID": "brief-001", "PEERPULSE_FROM": "alice"})


# add --machine reads host.json from a per-user folder; as root on Linux that folder is /var/lib.
HOST_DATA = {"darwin": ("Library", "Application Support", "peerpulse")}.get(sys.platform) or (
    (".local", "share", "peerpulse") if sys.platform.startswith("linux") and os.geteuid() != 0 else None)


@unittest.skipUnless(HOST_DATA, "add --machine runs from a per-user folder on Linux (not root) and macOS only")
class WorkerTest(RelayCase):
    """A worker identity, made with add --machine: attempts fence its claims, a cancel reaches a
    claimed task, release hands work back, and a pipeline step can run on a worker."""
    lease = 2

    def setUp(self):
        super().setUp()
        self.alice, self.bob = self.join("alice"), self.join("bob")
        self.worker = self.machine("laptop")

    def machine(self, host):
        """Mints a machine code as the relay host would, redeems it and returns the worker's config."""
        home = self.dir / "host-home"
        data = home.joinpath(*HOST_DATA)
        data.mkdir(parents=True)
        (data / "host.json").write_text(json.dumps({"db": str(self.db), "relay_port": self.port, "url": self.url,
                                                     "mode": "local", "service": "launchd"}))
        p = subprocess.run([BIN, "add", host, "--machine", "claude"], capture_output=True, text=True, timeout=60,
                           env=os.environ | {"HOME": str(home)})
        self.assertEqual(p.returncode, 0, p.stderr)
        code = re.search(r"peerpulse work --join (\S+)", p.stdout).group(1)
        agent = post(self.url, "/v1/join", {"code": code})["agents"][0]
        self.assertEqual(agent["agent"], f"{host}-claude")
        config = self.dir / f"{host}-claude.json"
        with os.fdopen(os.open(config, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600), "w") as f:
            json.dump({"url": self.url, "token": agent["token"]}, f)
        return config

    def send(self, task_id="w-001"):
        return run("send", "--config", self.alice, "--to", "laptop-claude",
                   "--task", self.task_file(dict(TASK, task_id=task_id), task_id + ".json"))["id"]

    def test_attempt_fencing(self):
        rid = self.send()
        self.assertEqual(run("claim", "--config", self.worker, rid)["attempt"], 0)
        run("progress", "--config", self.worker, rid, "working", expect=1)  # a worker must name its attempt
        run("progress", "--config", self.worker, rid, "working", "--attempt", 0)
        for _ in range(100):  # the worker goes silent and the lease lapses
            status = run("status", "--config", self.alice, rid)
            if status["state"] == "queued":
                break
            time.sleep(0.1)
        self.assertEqual((status["state"], status["attempt"]), ("queued", 1))
        self.assertEqual(run("claim", "--config", self.worker, rid)["attempt"], 1)
        run("progress", "--config", self.worker, rid, "late", "--attempt", 0, expect=1)
        run("reply", "--config", self.worker, rid, "--note", "late", "--status", "failed", "--attempt", 0, expect=1)
        run("reply", "--config", self.worker, rid, "--note", "Out of scope.", "--status", "declined", "--attempt", 1)
        status = run("status", "--config", self.alice, rid)
        self.assertEqual((status["reply_status"], status["attempt"]), ("declined", 1))

    def test_cancel_reaches_a_claimed_task(self):
        rid = self.send()
        run("claim", "--config", self.worker, rid)
        self.assertEqual(run("cancel", "--config", self.alice, rid)["state"], "cancelled")
        self.assertIn("cancelled", run("progress", "--config", self.worker, rid, "still here", "--attempt", 0, expect=1))
        run("reply", "--config", self.worker, rid, "--note", "x", "--status", "failed", "--attempt", 0, expect=1)
        run("release", "--config", self.worker, rid, "--attempt", 0, expect=1)
        self.assertEqual(run("status", "--config", self.alice, rid)["state"], "cancelled")

    def test_release_hands_the_task_back_once(self):
        rid = self.send()
        run("claim", "--config", self.worker, rid)
        run("release", "--config", self.worker, rid, expect=2)                   # --attempt is required
        run("release", "--config", self.alice, rid, "--attempt", 0, expect=1)     # only workers release
        self.assertEqual(run("release", "--config", self.worker, rid, "--attempt", 0)["state"], "queued")
        status = run("status", "--config", self.alice, rid)
        self.assertEqual((status["state"], status["attempt"]), ("queued", 1))
        run("release", "--config", self.worker, rid, "--attempt", 0, expect=1)   # a replay is stale
        self.assertEqual(run("claim", "--config", self.worker, rid)["attempt"], 1)
        events = [e["event"] for e in run("history", "--config", self.alice, "--request", rid)["events"]]
        self.assertEqual(events, ["sent", "claimed", "released", "claimed"])

    def test_two_step_pipeline_through_a_worker(self):
        one = self.task_file(dict(TASK, task_id="p-one", expected_files=["mid.txt"]), "p-one.json")
        two = self.task_file(dict(TASK, task_id="p-two", expected_files=["final.txt"]), "p-two.json")
        sent = run("send", "--config", self.alice, "--to", "bob", "--task", one, "--then", f"laptop-claude:{two}")
        first, last = sent["id"], sent["steps"][1]["id"]
        run("claim", "--config", self.worker, last, expect=1)  # pending until step 0 is answered
        run("claim", "--config", self.bob, first)
        (self.dir / "bob" / "mid.txt").write_text("middle\n")
        run("reply", "--config", self.bob, first, "--note", "Done", "--root", self.dir / "bob", "--attach", "mid.txt")
        claimed = run("claim", "--config", self.worker, last)
        self.assertEqual((claimed["pipeline"]["requester"], claimed["pipeline"]["step"]), ("alice", 1))
        inputs = self.dir / "w-in"
        run("fetch", "--config", self.worker, last, "--kind", "inputs", "--out", inputs)
        self.assertEqual((inputs / "mid.txt").read_text(), "middle\n")
        self.assertTrue((inputs / "previous-receipt.json").is_file())
        work = self.dir / "w-work"
        work.mkdir()
        (work / "final.txt").write_text("done\n")
        run("reply", "--config", self.worker, last, "--note", "Done", "--root", work, "--attach", "final.txt", "--attempt", 0)
        self.assertEqual(run("pipeline", "--config", self.alice, sent["pipeline"])["state"], "answered")
        out = self.dir / "result"
        run("fetch", "--config", self.alice, last, "--out", out)
        self.assertEqual(run("verify", out / ".taskparcel-receipt.json", "--task-id", "p-two", "--root", out,
                             "--require", "final.txt")["status"], "verified")


@unittest.skipUnless(TASKPARCEL, "taskparcel 0.2 is not installed next to this Python")
class CompatibilityTest(RelayCase):
    """TaskParcel 0.2 clients keep working against a PeerPulse relay, including an upgraded database."""

    def test_taskparcel_cli_round_trip(self):
        taskparcel = TASKPARCEL
        sender, worker = self.join("sender"), self.join("worker")

        def tp(*argv):
            p = subprocess.run([taskparcel, *map(str, argv)], capture_output=True, text=True, cwd=self.dir)
            self.assertEqual(p.returncode, 0, p.stderr)
            return json.loads(p.stdout)

        (self.dir / "input.txt").write_text("Synthetic handoff.\n")
        task = self.dir / "hello.json"
        task.write_text(json.dumps({"task_id": "hello-handoff", "scope": "Write hello.txt.", "allowed": ["Write hello.txt."],
                                    "not_allowed": ["Nothing real."], "expected_files": ["hello.txt"]}))
        rid = tp("send", "--config", sender, "--to", "worker", "--task", task, "--attach", "input.txt")["id"]
        self.assertEqual(tp("doctor", "--config", worker, "--peer", "sender")["agent"], "worker")
        self.assertEqual([t["id"] for t in tp("inbox", "--config", worker)["tasks"]], [rid])
        tp("claim", "--config", worker, rid)
        tp("fetch", "--config", worker, rid, "--kind", "inputs", "--out", "in")
        (self.dir / "hello.txt").write_text("Hello, teammate!\n")
        tp("reply", "--config", worker, rid, "--note", "Done", "--attach", "hello.txt")
        tp("fetch", "--config", sender, rid, "--out", "out")
        self.assertEqual(tp("verify", "out/.taskparcel-receipt.json", "--task-id", "hello-handoff",
                            "--root", "out", "--require", "hello.txt")["status"], "verified")

    def test_in_place_upgrade_from_a_running_taskparcel_relay(self):
        bindir = Path(sys.executable).parent
        kit = self.dir / "kit"
        subprocess.run([bindir / "taskparcel", "init", "--dir", kit], check=True, capture_output=True)
        old = subprocess.Popen([bindir / "taskparcel", "serve", "--config", kit / "relay.json",
                                "--db", kit / "relay.sqlite3", "--port", "0"], stdout=subprocess.PIPE, text=True)
        port = json.loads(old.stdout.readline())["port"]
        for name in ("sender", "worker"):
            path = kit / f"agent-{name}.json"
            path.write_text(json.dumps(json.loads(path.read_text()) | {"url": f"http://127.0.0.1:{port}"}))
        rid = run("send", "--config", kit / "agent-sender.json", "--to", "worker", "--task", kit / "task.json")["id"]
        old.terminate()
        old.wait(10)
        old.stdout.close()
        new = subprocess.Popen([BIN, "serve", "--db", kit / "relay.sqlite3",
                                "--port", str(port), "--import-taskparcel", kit / "relay.json"],
                               stdout=subprocess.PIPE, text=True)
        try:
            json.loads(new.stdout.readline())
            self.assertEqual([t["id"] for t in run("inbox", "--config", kit / "agent-worker.json")["tasks"]], [rid])
            run("claim", "--config", kit / "agent-worker.json", rid)
            self.assertEqual(run("status", "--config", kit / "agent-sender.json", rid)["state"], "claimed")
        finally:
            new.terminate()
            new.wait(10)
            new.stdout.close()

    def test_upgrade_imports_taskparcel_tasks(self):
        legacy = self.dir / "legacy.sqlite3"
        with sqlite3.connect(legacy) as c:
            c.execute("""CREATE TABLE tasks(id TEXT PRIMARY KEY, sender TEXT NOT NULL, recipient TEXT NOT NULL,
                         task_id TEXT NOT NULL, state TEXT NOT NULL, task TEXT NOT NULL, inputs TEXT NOT NULL,
                         result TEXT, UNIQUE (sender,task_id))""")
            c.execute("INSERT INTO tasks VALUES (?,?,?,?,?,?,?,NULL)", ("a" * 32, "sender", "worker", "t1", "queued",
                                                                        json.dumps(TASK), "[]"))
            c.execute("INSERT INTO tasks VALUES (?,?,?,?,?,?,?,NULL)", ("b" * 32, "sender", "worker", "t2", "claimed",
                                                                        json.dumps(TASK), "[]"))
        run("admin", "--db", legacy, "agents")   # opening the store imports once
        with sqlite3.connect(legacy) as c:
            rows = c.execute("SELECT task_id, state, lease_until IS NOT NULL FROM pp_tasks ORDER BY task_id").fetchall()
        self.assertEqual(rows, [("t1", "queued", 0), ("t2", "claimed", 1)])  # imported claims can still lapse


if __name__ == "__main__":
    unittest.main()
