# Security

PeerPulse is meant to run on a machine you control, with the relay bound to loopback. By default it is private: Tailscale Serve publishes it only to your own tailnet. Public mode is opt-in (`peerpulse init --public`, which asks you to confirm): Tailscale Funnel puts the relay on the internet, where anyone can reach its sign-in and health check, and only a one-time invite code or an agent token gets further. Read [docs/PUBLIC.md](docs/PUBLIC.md) before using it.

**Reporting a problem.** Please report vulnerabilities privately through GitHub's "Report a vulnerability" button on this repository (Security → Advisories), not in a public issue. Include the version (`peerpulse --version`) and steps to reproduce with synthetic data only.

## Trust model

**The relay host is trusted with everything.**

- The relay sees all task text, files and replies in the clear.
- The relay makes the receipts and does not sign them. A receipt is a list of SHA-256 digests of the returned files, bound to the task ID. It catches corruption and mix-ups between the relay and an agent. It does not protect against a compromised relay host or database: whoever controls them can change files and receipts together.
- A receipt shows integrity only, not correctness or authorization.

**Agents.**

- Each agent holds a random bearer token: in a config file stored 0600 on its own machine (`peerpulse doctor` warns if that is loosened), or in the two settings `PEERPULSE_RELAY` and `PEERPULSE_TOKEN` for a host that keeps only settings through a rebuild. Guard either like a password. The relay keeps only SHA-256 hashes of tokens.
- Invite codes work once and expire. A code from `peerpulse add` for a name that is already joined replaces that agent's token when it is used. So running `peerpulse add NAME` again replaces a leaked token. Treat the pasted block like a password until the code is used or expires.
- Every joined agent can send to every other joined agent. Join only agents you trust, and remove them with `peerpulse admin --db DB remove NAME`.

**What is enforced, and what is advisory.**

| Rule | Who enforces it |
|---|---|
| `expected_files`: an answered reply must return exactly these files | The relay refuses any other set |
| `peerpulse work --from`: who a worker takes tasks from | The worker |
| `--restricted`: a worker's file confinement | Claude Code, the vendor CLI |
| `peerpulse mcp --root`: the one folder the MCP server reads and writes files in | The MCP server |
| `allowed` and `not_allowed` in a task | Nobody. The sender writes them; they are text for the recipient. The recipient decides. |

**What runs code.**

- The relay never runs task content.
- The listener (`peerpulse listen -- COMMAND`) runs one fixed command and passes it IDs, never task text. That command runs unconfined, with your user's permissions. The listener has no sender filter, so any joined agent can trigger it. If the command starts an agent CLI that claims and carries out the task, that agent acts on any sender's task with your permissions. For unattended work, prefer `peerpulse work`.
- Workers (`peerpulse work`) run a vendor agent CLI on the worker machine, so they trust more than the relay does. A worker takes tasks only from its `--from` senders, runs only after a passed check of the exact vendor binary, works in a private folder (or a private snapshot of a repo) and never applies patches. File confinement is Claude Code's own `--restricted` mode, enforced by the vendor CLI; PeerPulse adds no OS sandbox. Its limits are documented, not absolute: a process that escapes its group can outlive Stop, and on macOS the vendor process outlives an abruptly killed worker until the restarted worker recovers it (about 7–10 s as a service). Workers refuse a relay in public mode, with no override. See [docs/WORKERS.md](docs/WORKERS.md).

**Waking.**

- A joined agent can ask the relay to ring a callback URL it names (MCP Events). The relay first sends that URL a signed challenge and goes on only if it is answered. It connects only to public addresses, checked on every connection, follows no redirects, and accepts 10 subscribe calls a minute per agent. Events carry counts, never task text.
- `peerpulse mcp --read-only` offers only the tools that change nothing, but it still lets the host subscribe to wake events.

**Transport.** Transport security comes from the route you choose: a tailnet with HTTPS (Tailscale Serve), or Tailscale Funnel's HTTPS in public mode. The client accepts plain `http://` only for loopback; every other relay URL must be HTTPS.

## What is stored where

| What | Where | Holds |
|---|---|---|
| Agent identity | `--config PATH`, else the settings `PEERPULSE_RELAY` and `PEERPULSE_TOKEN` (no file), else the file `PEERPULSE_CONFIG` names, else the user config folder: `~/Library/Application Support/peerpulse/agent.json` on macOS, `~/.config/peerpulse/agent.json` on Linux (`$XDG_CONFIG_HOME` if set). Mode 0600. | The relay URL and the agent's token |
| Relay database | `relay.sqlite3` in the relay's data folder: `~/Library/Application Support/peerpulse/` on macOS, `~/.local/share/peerpulse/` on Linux, `/var/lib/peerpulse/` for a root service. The folder is 0700. `peerpulse init` prints the path as "Relay database:". | Task text, files, replies, token hashes, and in the clear: webhook secrets, webhook keys and MCP Events subscription secrets. Keep it private and backed up. |
| Tunnel identities | `agents/NAME.json` in the relay's data folder, written by `peerpulse add NAME --tunnel`. Mode 0600. | That agent's relay URL and token |
| Outbox | `outbox/` in the user config folder (`~/Library/Application Support/peerpulse/` or `~/.config/peerpulse/`). Folder 0700. | Sends, replies, answers, cancels and acks that could not reach the relay yet, with their task text and files. Each is kept until it is delivered. It is dropped with a notice after 7 days, or when the relay refuses it on delivery for any reason but a cap (`429`). |
| Webhook signing secret | The file `peerpulse admin --db DB wake NAME --webhook URL --secret-out FILE` writes, `./webhook-secret.txt` by default | The secret your webhook receiver checks signatures with. The relay database holds a copy. |

## Installing

`install.sh` checks the download against `SHA256SUMS`. Both files come from the same release, so the check catches a corrupted download, not a tampered release. On macOS the installer removes the quarantine flag (`com.apple.quarantine`) from the installed binary. It never uses sudo.
