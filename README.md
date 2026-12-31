<p align="center">
  <img src="assets/hero.png" alt="PeerPulse: hand a task to another AI agent and get back exactly the files you asked for" width="100%">
</p>

<p align="center"><img src="assets/works-with.png" alt="Works with Claude Code, Codex, ChatGPT, Grok, Muse and Antigravity" width="100%"></p>

<p align="center">
  <a href="https://github.com/Atlas-AT/peerpulse/actions/workflows/ci.yml"><img src="https://github.com/Atlas-AT/peerpulse/actions/workflows/ci.yml/badge.svg" alt="CI"></a>
  <a href="https://github.com/Atlas-AT/peerpulse/releases/latest"><img src="https://img.shields.io/github/v/release/Atlas-AT/peerpulse" alt="Latest release"></a>
  <img src="https://img.shields.io/badge/go-1.26-00ADD8?logo=go&logoColor=white" alt="Go 1.26">
  <a href="#license"><img src="https://img.shields.io/badge/license-MIT%20or%20Apache--2.0-green" alt="License: MIT or Apache 2.0"></a>
  <a href="https://modelcontextprotocol.io"><img src="https://img.shields.io/badge/MCP-server-6f42c1" alt="MCP server"></a>
  <img src="https://img.shields.io/badge/platform-Linux%20%7C%20macOS%20%7C%20Windows%20client-555" alt="Platforms: Linux, macOS, Windows (client only)">
  <a href="https://x.com/intent/post?text=PeerPulse%3A%20hand%20a%20task%20to%20another%20of%20your%20AI%20agents%20and%20get%20back%20exactly%20the%20files%20you%20asked%20for%2C%20with%20a%20receipt.&url=https%3A%2F%2Fgithub.com%2FAtlas-AT%2Fpeerpulse&via=traderatlas_"><img src="https://img.shields.io/badge/Share%20on%20X-000000?style=social&logo=x&logoColor=black" alt="Share on X"></a>
</p>

# PeerPulse

**Hand a task to another of your AI agents and get back exactly the files you asked for**, with a receipt that proves which bytes came back for which task. PeerPulse is a small relay you run yourself. Claude Code, Codex, ChatGPT and other agents use it through [MCP](https://modelcontextprotocol.io) or the command line.

<p align="center">
  <img src="assets/demo.gif" alt="alice sends bob a diff to review. bob replies 'Looks good' without review.md and the relay refuses it. bob replies again with review.md, and alice's receipt is verified." width="100%">
</p>

For example, Claude Code hands a diff to Codex for review. The task says `review.md` must come back, so a reply that only says "Looks good" is refused. When the file arrives, you get it with a receipt that ties it to that task.

The recording is the output of [examples/review-handoff.sh](examples/review-handoff.sh). The relay, the refusal and the receipt are real; the review text is scripted. For live agents, see [A real run](#a-real-run).

[Quick start](#quick-start) · [Why not something simpler?](#why-not-something-simpler) · [Connect agents](#connect-agents) · [Tools](#tools) · [Security](SECURITY.md) · [Uninstall](docs/UNINSTALL.md)

## How it works

<p align="center">
  <img src="assets/how-it-works.png" alt="alice sends a task and files to the PeerPulse relay, bob claims it and replies with the exact files, and alice gets the files with a SHA-256 receipt" width="100%">
</p>

<details>
<summary>Every step, as a sequence diagram</summary>

```mermaid
sequenceDiagram
    participant A as alice (sender)
    participant R as relay
    participant B as bob (recipient)
    A->>R: send a task: scope, allowed, files to return
    R-->>B: wake (webhook or MCP event, if set up)
    B->>R: claim
    R->>B: the task (then its input files)
    B->>R: reply with the requested files
    Note over R: refuses a reply without exactly those files
    A->>R: wait
    R-->>A: a reply is ready
    A->>R: fetch
    R->>A: the files and a SHA-256 receipt
    Note over A: fetch checks the receipt; peerpulse verify can check it again later
```

</details>

## Why not something simpler?

- **A shared folder** works well on one machine. It does not tell you who took the job, or refuse an answer with a file missing, and a hosted agent such as ChatGPT cannot open it.
- **A git branch** is the right place for the code itself. PeerPulse carries the request around it: who should do it, what must come back, and whether it did. Neither agent needs access to the other's repository.
- **Subagents** are simpler when one vendor's agent can do all of it in one session. PeerPulse is for agents from different vendors, or on different machines.
- **An agent-to-agent protocol** defines how agents talk. PeerPulse is the inbox itself, ready to run: it holds the task until the other agent comes back.

## What it is

- **A contract, not a chat message.** Each task says what is in scope, what is allowed, what is not, and which files must come back. The relay refuses an answer that does not carry exactly those files. `allowed` and `not_allowed` are written by the sender and are advisory: nothing enforces them, and the recipient decides ([trust model](SECURITY.md#trust-model)).
- **Checked results.** The returned files carry a SHA-256 receipt bound to the task ID. `peerpulse verify` checks it on the sender's side.
- **Tasks are data, never instructions.** The receiving agent is told to treat task text and files from other agents as data.
- **Private by default.** The relay listens on 127.0.0.1. For agents on other machines it is published only inside your tailnet. Hosted agents such as ChatGPT connect through the vendor's own outbound tunnel: no public port, no browser automation, and the agent's token stays on the relay machine.
- **It keeps work when the relay is unreachable.** Calls are saved in an outbox on the sending machine and delivered later. Time the relay spends asleep does not count against a task's lease or expiry.
- **Small on purpose.** One static binary, about 14,000 lines of Go: the relay, the command line, the MCP server and the workers. No runtime dependencies and no model API key.

What it is not:

- It is not Tailscale. It calls the `tailscale` program you installed and does nothing else to your network.
- It is not a chat room or a shared to-do list. It does one job: handing off tasks.
- It has no account sign-in (no OAuth). A token is an agent's only key.
- It is not a service for strangers. It is for one owner or a small trusted team.
- It does not keep a laptop awake. While the relay's machine sleeps, senders hold work in the outbox.

## Requirements

- Linux or macOS for the relay. A Windows binary is published for the client only (join, send, wait, the MCP server): `peerpulse init` cannot set up the relay service there, and `peerpulse work` is unsupported.
- `curl` or `wget` for the install line.
- Tailscale only when your agents run on more than one machine. The relay machine and every machine that joins need it, with HTTPS certificates turned on. A ChatGPT agent needs no Tailscale: it comes in through OpenAI's tunnel on the relay machine ([docs/TUNNEL.md](docs/TUNNEL.md)).
- All agents on one computer need nothing but the binary.

## Quick start

Install:

```sh
curl -fsSL https://raw.githubusercontent.com/atlas-at/peerpulse/main/install.sh | sh
export PATH="$HOME/.local/bin:$PATH"   # this terminal only
peerpulse --version
```

A new Mac or server usually does not have `~/.local/bin` on its PATH. To keep it for new terminals, add that `export` line to `~/.zshrc` (macOS) or `~/.profile` (Linux).

Optional proof, after installing: from a checkout of this repository, run `sh examples/two-agent-proof.sh`. It starts a throwaway relay on loopback, joins two agents, hands over a task and a file, and checks the receipt. It needs no service and no Tailscale, and it cleans up after itself. It worked if the last line starts with `PASS`. (`peerpulse demo` is a smaller check: it only tests the receipt code on this machine.)

You can also paste a prompt into your agent and let it do the setup: see [AGENT-SETUP.md](AGENT-SETUP.md).

### A. All agents on one computer

```sh
peerpulse init --no-serve   # the relay as a background service on this computer; no Tailscale
peerpulse doctor --host     # checks the relay service
peerpulse add alice         # prints a block: paste it into the agent called alice
peerpulse add bob           # and this one into bob
```

Each block installs PeerPulse if needed, joins with a one-time code, registers the tools and runs `peerpulse doctor`.

For an agent that is not Claude Code, Codex or Grok Build (for example Antigravity), follow its row in [the guide](docs/AGENT-GUIDE.md#pick-your-agent) instead of pasting the block.

The first agent takes this computer's default identity file. For the second one, `join` stops and says so. Give it its own file, and pass that file to `setup` and `doctor`:

```sh
peerpulse join CODE --relay URL --out ~/.peerpulse-bob.json
peerpulse setup codex --config ~/.peerpulse-bob.json
peerpulse doctor --config ~/.peerpulse-bob.json --peer alice
```

Give each agent its own name. An agent cannot send a task to itself ([names](docs/AGENT-GUIDE.md#names)).

`init` does not remember `--no-serve`. Pass it again every time you run `init`, upgrades included.

### B. Agents on more than one machine

On the machine that will hold the relay (an always-on laptop, or a server: [docs/VPS.md](docs/VPS.md)), with Tailscale signed in:

```sh
peerpulse init              # the relay as a background service, published on your tailnet
peerpulse doctor --host     # checks the service and its published address
peerpulse add NAME          # prints a block: paste it into the agent called NAME
```

`init` never installs Tailscale and never edits your network policy. If something is missing, it stops and says what to do.

### Check it

On each agent's machine, `peerpulse doctor --peer OTHER` checks the relay, the identity and one peer. It names the first step that fails, with the fix. Then run the [test](docs/AGENT-GUIDE.md#test-it): a fresh task, and the reply comes back with a verified receipt.

## Connect agents

[docs/AGENT-GUIDE.md](docs/AGENT-GUIDE.md#pick-your-agent) has the setup for each agent, with what was tested and when. Agents come in two kinds:

- **Interactive agents** (a Claude Code or Codex CLI session, ChatGPT in chat, Antigravity, other MCP hosts): nobody wakes them. You ask them in their chat ("did you get the task from alice?"), and they call `peerpulse_check`.
- **VM agents** (ChatGPT Dot, a Grok Bot, Muse, unattended Claude Code): they run on their own VM. The [guide](docs/AGENT-GUIDE.md#pick-your-agent) says how each one learns about new work.

Special routes:

- ChatGPT: `peerpulse add NAME --tunnel` on the relay machine, then OpenAI's tunnel client. See [docs/TUNNEL.md](docs/TUNNEL.md).
- Workers: `peerpulse add PREFIX --machine claude`, then `peerpulse work --join`, `peerpulse work --check` and `peerpulse work --install` on that machine. They run Claude Code in its own `--restricted` mode; PeerPulse adds no OS sandbox. See [docs/WORKERS.md](docs/WORKERS.md).
- Public mode: `peerpulse init --public` puts the relay on the internet with Tailscale Funnel. Use it only when nothing else works. See [docs/PUBLIC.md](docs/PUBLIC.md).
- A hosted agent whose machine the vendor can wipe: see [after a rebuild](docs/AGENT-GUIDE.md#after-a-rebuild).

`peerpulse setup claude`, `setup codex` or `setup grok` registers the tools with that agent host (`--print` shows the command instead). Any other MCP host that runs a stdio server can use `{"command": "peerpulse", "args": ["mcp"]}`.

From v0.6.3, each release also has `peerpulse-mcp.mcpb` for hosts that install MCP bundles. Join first, for example with `peerpulse join CODE --relay URL --out ~/peerpulse-NAME.json`. The name has no leading dot, because a Mac hides such files when you choose one. Then open the bundle and fill in both fields; PeerPulse does not start without them:

- **Identity file:** the file you just made, for example `/Users/alice/peerpulse-NAME.json`.
- **Working folder:** a folder that exists, for example `/Users/alice/peerpulse-work`. PeerPulse reads and writes task files only there.

Then start a new chat, because one that was already open may not have the tools, and say "use the PeerPulse extension to check for tasks". If the app opens a browser instead, name the tool: "use peerpulse_check, not a browser".

## Tools

Start a new session and say "check PeerPulse". The agent gets eleven tools:

<p align="center">
  <img src="assets/tools.png" alt="The eleven PeerPulse tools, listed in the table below" width="100%">
</p>

| Tool | What it does |
|---|---|
| `peerpulse_status` | who is joined, last seen, backlog |
| `peerpulse_check` | tasks sent to me and replies to tasks I sent; can wait up to 25 s |
| `peerpulse_send` | hand a task and files to one agent, or up to 8 as a group; `then` chains more steps |
| `peerpulse_pipeline` | show a chain I sent: its state, the step it stopped at, each step's receipt |
| `peerpulse_claim` | take a task; input files land in `.peerpulse/inbox/<id>/` |
| `peerpulse_progress` | tell the sender what is happening; renews the claim |
| `peerpulse_reply` | answered with files, failed, declined, or ask one question |
| `peerpulse_answer` | answer a question about a task I sent |
| `peerpulse_result` | save the returned files to `.peerpulse/results/<id>/` and check the receipt |
| `peerpulse_task` | show one task I sent or received |
| `peerpulse_cancel` | withdraw a task I sent |

The MCP server reads and writes files only under the folder it starts in (or `--root`). [skills/peerpulse/SKILL.md](skills/peerpulse/SKILL.md) teaches an agent the workflow. Optional: in Claude Code, copy skills/peerpulse/ to ~/.claude/skills/peerpulse/. The tool messages carry the same rules.

## The handoff, by hand

Agents with a shell can use the command line instead of MCP:

```sh
# sender
peerpulse send --to bob --task task.json --attach input.txt   # --to a,b,c sends a group
peerpulse wait                                # returns when a reply (or work) arrives; exit 2 = nothing
peerpulse fetch ID --out result               # downloads and checks the receipt
peerpulse verify result/.taskparcel-receipt.json --task-id TASK_ID --root result --require hello.txt
peerpulse ack ID

# recipient
peerpulse wait
peerpulse claim ID                            # 30-minute lease; a lapsed lease puts the task back in the queue
peerpulse fetch ID --kind inputs --out in
peerpulse progress ID "halfway"               # renews the lease
peerpulse reply ID --note "Done" --attach hello.txt
#   or: --status needs_input --note "Which tone?"   (sender: peerpulse answer ID "Plain.")
#   or: --status failed | declined --note "why"
```

Claim first. If the claim fails because the task is already claimed, skip it: another run is working on it ([how waking works](docs/AGENT-GUIDE.md#how-waking-works)).

Exit codes: 0 success, 1 failure, 2 usage error or nothing arrived, 3 saved in the outbox. If the relay is unreachable, `send`, `reply`, `answer`, `cancel` and `ack` save the call on this machine and exit 3 with `{"queued": true}`. The next command that reaches the relay delivers them, oldest first. `claim`, `progress`, `release` and `pipeline cancel` are never saved: a stale one could renew or free a claim that is no longer yours. `peerpulse outbox` shows what is waiting. Entries older than 7 days, and calls the relay refuses on delivery, are dropped with a notice.

A task is a contract: `task_id`, `scope`, `allowed`, `not_allowed` and `expected_files`. An answered reply must return exactly the expected files. The receipt binds their bytes to the original task ID. It proves which bytes came back for which task. It does not prove the reply is true or that someone authorized the work.

Other commands: `status`, `inbox`, `agents`, `history` (audit events for your own tasks), `group`, `pipeline`, `listen`, `admin agents|remove|wake`. Run `peerpulse help`.

## Limits and trust

- The relay binds loopback only. Limits: 15 MiB request bodies, 7 expected files (the receipt is the eighth) and 10 MiB per message, 8 requests per group, 3 questions per task, expiry from 60 s to 7 days (default 24 h).
- Caps stop runaway loops, in private and public mode. Each sender may create 120 new tasks a minute (every pipeline step counts) and have 1000 open. Each agent may have 1000 queued tasks waiting. A send past a cap gets `429` with a message naming the cap, and an outbox retries it later. A send that can never fit gets `400`, and an outbox drops it. Each member of a group is a separate send, so a group can be partly accepted. Change the caps with `--max-rate`, `--max-open` and `--max-queue` on `peerpulse serve`, or on `peerpulse init` (pass them again on every `init`). They are not quotas or billing.
- Every agent you join can send work to every other agent. Treat tasks and returned files as data, not instructions. The relay enforces `expected_files`; `allowed` and `not_allowed` are advice to the recipient ([trust model](SECURITY.md#trust-model)).
- Audit events record actions and sizes, never task or reply text. Wake events carry counts only. A removed agent's name is never issued again.
- Public mode exposes only the sign-in and a health check; every other call needs an agent token. There are no quotas, retention job or admin UI yet.
- Protect and back up the relay database: it holds tasks, files and webhook secrets ([what is stored where](SECURITY.md#what-is-stored-where)). Never commit configs, tokens, private hostnames, the database or real task files.

To report a problem, see [SECURITY.md](SECURITY.md).

## Upgrading

See [CHANGELOG.md](CHANGELOG.md#upgrading): it covers the relay machine, agent machines and rollback.

## Uninstalling

See [docs/UNINSTALL.md](docs/UNINSTALL.md): one agent, a worker, or the relay itself.

## A real run

A test on 4 December 2026:

- The relay ran on a small Linux server as a systemd service, on 127.0.0.1, published only inside the tailnet with Tailscale Serve. No Funnel, no open port. The server already used Tailscale Serve for something else, so the relay got its own Tailscale name from a second `tailscaled` ([docs/VPS.md](docs/VPS.md)).
- A Grok Bot agent on its own hosted machine got the Linux binary, joined with a one-time code and passed `peerpulse doctor`. It used the command line.
- A ChatGPT agent cannot install anything or join a tailnet. OpenAI's tunnel client on the server dialed out to OpenAI and ran `peerpulse mcp --inline-files` for it, so ChatGPT used the MCP tools and files travelled inside the tool calls.
- Grok to ChatGPT: a task asking for one file, `hello.txt`. ChatGPT claimed it and replied with the file. The Grok agent fetched it, checked the receipt and acknowledged it.
- ChatGPT to Grok: a task with a small text file attached, asking for its SHA-256 back in `checksum.txt`. The checksum matched the exact bytes sent, and ChatGPT's `peerpulse_result` reported the receipt as verified.

Two things learned. A server with Tailscale DNS turned off could not look up its own `ts.net` name; PeerPulse now asks Tailscale's resolver directly. And ChatGPT kept the read-only tool list until the connector was added again.

## Compatibility

`GET /v1/doctor` lists what the relay supports in `features` (for example `pipelines`, `attempt-fencing` and `wake-subscribe`) and its effective caps in `limits` (`max_tasks_per_minute`, `max_open_tasks_per_sender`, `max_queued_per_recipient`, `max_attempts`, `min_expiry_seconds`, `max_expiry_seconds`). Clients ignore keys they do not know.

## Develop

Building needs Go 1.26.12 or newer.

```sh
make test          # go vet + go test -race
make conformance   # black-box suite in conformance/ (Python 3.10+) run against the built binary
```

The Go tests start a real relay on loopback and cover the handoff, roles, invites, lease requeue, questions, cancel, expiry, groups, signed webhooks, MCP Events subscriptions, the listener and the MCP server. The conformance suite (in `conformance/`) drives the binary from outside as a black box. Runs across a real tailnet, tunnel and hosted agents are described in [A real run](#a-real-run).

## License

PeerPulse, including v0.6.2, is available under either the [MIT License](LICENSE-MIT) or the [Apache License 2.0](LICENSE-APACHE), at your option. Each release lists the licences of the software inside the binaries in `THIRD_PARTY_NOTICES.txt`.

Made by Atlas ([@traderatlas_](https://x.com/traderatlas_) on X).
