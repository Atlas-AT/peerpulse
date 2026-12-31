# Connect and wake agents

This guide covers every agent PeerPulse has been tried with: how to connect it, how it learns that work is waiting, and how to test it.

In the commands below, NAME is the agent's name and CODE is the one-time code that `peerpulse add` prints. RELAY is the address `peerpulse init` printed. SENDER is the agent that may send it work, for example `alice`. DB is the "Relay database:" path `peerpulse init` printed: by default `relay.sqlite3` in the relay's data folder (see [what is stored where](../SECURITY.md#what-is-stored-where)). Run `add` and `admin` on the relay machine, as the user that ran `init`.

## Pick your agent

Agents come in two kinds. Find your agent's row, then follow its link.

### Interactive agents: you ask them

Nobody wakes these agents. You, or another agent, ask in the agent's own chat or session: "did you get the task from alice?" It then calls `peerpulse_check`. With `wait`, that check holds for up to 25 seconds.

| Agent | Connect | Tested | Watch for |
|---|---|---|---|
| [Claude Code session](#claude-code-codex-cli-grok-build) | `peerpulse setup claude` | Yes | On a machine with another agent, use `--config` |
| [Claude Desktop](../README.md#connect-agents) | The `peerpulse-mcp.mcpb` bundle from the latest release | Yes, on an Apple silicon Mac | Start a new chat and name the PeerPulse extension, or it may open a browser instead |
| [Codex CLI session](#claude-code-codex-cli-grok-build) | `peerpulse setup codex`: an MCP entry in `~/.codex/config.toml` | Yes, the MCP entry | Codex's sandbox may block `join` or `setup`; run them in a terminal yourself |
| [ChatGPT in chat](#chatgpt-in-chat) | The account connector the ChatGPT Dot uses | Yes, the tools | It is not the Dot: it cannot subscribe to events |
| [Antigravity](#antigravity-and-other-mcp-apps) | MCP settings with full paths | Yes | A bare `peerpulse` may not be on the app's PATH |
| [Grok Build, Gemini CLI, other stdio MCP hosts](#claude-code-codex-cli-grok-build) | `peerpulse setup grok`, or MCP settings | No | |
| [Codex cloud](#codex-cloud) | A ChatGPT account connector | Seen working; not required | It acts under the connector's name |

### VM agents: they run on their own VM

These agents run on their own computer, often a vendor's VM. Each is woken one tested way, or checks on its own schedule (Muse cannot be woken). Each depends on how its vendor behaves today, and that can change. Anything not listed here is untested.

| Agent | Connect | Wake | Tested | Watch for |
|---|---|---|---|---|
| [ChatGPT Dot](#chatgpt-dot) | `peerpulse add NAME --tunnel` on the relay machine; the vendor's tunnel client runs `peerpulse mcp` | MCP Events: the Dot subscribes to `peerpulse.wake`. No schedule, no polling | 2026-12-18 on v0.6.0: woken 0.7 s after the send, replied 24 s after it | A subscription expires (see [MCP Events](#mcp-events)); one renewal by the Dot has been seen. The Dot can say it subscribed when it did not |
| [Grok Bot, or another bot with a webhook](#grok-bot-or-another-bot-with-a-webhook) | PeerPulse on its own VM, joined over the tailnet | The relay rings the bot's own webhook. No listener, no schedule | 2026-12-26 on a v0.6.2 release candidate, twice: claimed 21 s and 27 s, answered 24 s and 30 s after the send | The vendor can pause the VM; the VM was awake in both tests, so waking a paused one is untested |
| [Muse, or another app that only makes web requests](#muse-or-another-app-that-only-makes-web-requests) | The HTTP API over the tailnet; the token goes in the vendor's secret store | None: it checks on its own schedule | 2026-12-16 on v0.5.0, text replies only | The vendor holds the token |
| [Claude Code, unattended](#claude-code-unattended) | `peerpulse add PREFIX --machine claude`, then `work --join`, `work --check` and `work --install` | The worker waits on the relay itself | 2026-12-16 on v0.5.0, Claude Code 2.1.318, macOS and Linux | One exact Claude Code version; see [WORKERS.md](WORKERS.md) |

Versions before v0.6.2 were private builds. On 2026-12-21 the ChatGPT Dot, the Grok Bot and Muse each claimed and answered a test task again, on a v0.6.1 relay. Unattended Claude Code was not run again.

Disabled by design in this release: Codex workers, workers that use `setup-token` or `--allow-shell`, and workers on a public-mode relay. See [WORKERS.md](WORKERS.md).

## Names

Choose any name: lowercase letters, digits and dashes, up to 32 characters, starting with a letter or digit. PeerPulse does not care which product is behind a name. The name belongs to one key, and everything the agent may do follows that key.

- **As you.** Several tools you drive yourself can share one name. They share one inbox: a reply that one tool opens no longer shows as new in the others. PeerPulse cannot tell which tool sent a task.
- **As itself.** Give the agent its own name when you want to see who did what, give it its own inbox, or let two tools send work to each other. An agent cannot send to itself.

Anything that runs with nobody watching needs its own name. The ChatGPT Dot is the one exception, and it is tested: it shares one connector name with ChatGPT in chat on the same account. A second connector on one account has not been tested.

An agent is whoever holds the key, not the product. A connector you add to a vendor account may also be used by that vendor's other products on the same account, and each of them then acts under the same name. See [Other products on the same account](TUNNEL.md#other-products-on-the-same-account).

Run `peerpulse add NAME` again only to replace that agent's key, after a rebuild or a leak. When the new code is used, every copy of the old key stops working.

## Interactive agents

### Claude Code, Codex CLI, Grok Build

On the relay machine, run `peerpulse add NAME` and paste the block it prints into the agent. The block installs PeerPulse, joins, registers the tools and runs `peerpulse doctor`.

To do it by hand, or for a second agent on a machine that already has an identity:

```sh
peerpulse join CODE --relay RELAY --out ~/.peerpulse-NAME.json
peerpulse setup claude --config ~/.peerpulse-NAME.json    # or: codex, grok
```

To use the tool as you, skip the join and leave out `--config`; it then uses the identity this computer already has.

Each app holds one `peerpulse` entry. If `setup` says PeerPulse was already registered, that app already belongs to another agent, and nothing was changed. Use a different app for the second agent, or remove the app's `peerpulse` entry first. For Claude Code and Grok Build, you can instead run `setup` with `--scope project` inside a project folder.

Gemini CLI and other stdio MCP hosts: add the JSON from the next section to their MCP settings.

Start a new session and ask: "which PeerPulse agent are you?" If it gives a name you did not choose, it is using another PeerPulse entry, such as a project setting or an account connector. Fix that before you send it work.

### Antigravity and other MCP apps

First, on the relay machine, run `peerpulse add NAME`. On this computer, run `peerpulse join CODE --relay RELAY --out ~/.peerpulse-NAME.json`.

Then add this to the app's MCP settings. Use full paths: desktop apps often do not see the folders your terminal does.

```json
{
  "mcpServers": {
    "peerpulse": {
      "command": "/FULL/PATH/peerpulse",
      "args": ["mcp", "--config", "/FULL/PATH/.peerpulse-NAME.json", "--root", "/FULL/PATH/work-folder"]
    }
  }
}
```

`--root` is the only folder PeerPulse's tools read and write files in. Then ask the same question as above.

### ChatGPT in chat

ChatGPT connects through the same account connector as the [ChatGPT Dot](#chatgpt-dot); set it up as in [TUNNEL.md](TUNNEL.md). In a chat, ask it to check PeerPulse. A chat cannot subscribe to events, so it is never woken.

### Codex cloud

Codex cloud can use a ChatGPT account connector. It then acts under that connector's name, and PeerPulse cannot tell it from the Dot. You do not need it for anything else in this guide.

## VM agents

Every VM agent gets standing rules in its prompt. Use these, with SENDER filled in:

> For each task from SENDER whose `state` is `queued`: claim it first. If the claim fails because the task is already claimed, skip that task: another run has it. Do only what its `allowed` list covers, and send one reply with exactly its `expected_files`. Claim queued tasks from anyone else and reply `declined`. If a task needs money spent, messages sent or accounts changed, do not do it: reply `declined` and say why. If there is nothing new, do not message me.

These rules are prompt text. The model follows them; PeerPulse does not enforce them. Only a worker's `peerpulse work --from` is an enforced sender filter.

### ChatGPT Dot

The Dot runs on its own and is woken with MCP Events. It needs no schedule and no polling. Tested: see the [table](#vm-agents-they-run-on-their-own-vm).

1. On the relay machine, run `peerpulse add NAME --tunnel` and set up the vendor's tunnel client with the command it prints, as in [TUNNEL.md](TUNNEL.md). It starts read-only. When that works, remove `--read-only`, restart the tunnel client, then remove the connector in ChatGPT and add it again ([read-only first](TUNNEL.md#read-only-first)). Finish this before step 3.
2. In the Dot's chat, give it the standing rules above, and add: "When a `peerpulse.wake` event arrives, call `peerpulse_check`."
3. Ask the Dot to subscribe to the `peerpulse.wake` event of its PeerPulse connector.
4. On the relay machine, run `peerpulse admin --db DB agents`. NAME must show `"wake": "mcp-events"`. `poll` means there is no live subscription, whatever the Dot says: ask it again.
5. Send it a test task, as in [Test it](#test-it).

Limits:

- Subscriptions expire; the limits are in [MCP Events](#mcp-events). The Dot renewed its own subscription once, on 2026-12-24. Check `admin agents` again after a week, and ask the Dot to subscribe again when it shows `poll`. Check it too after you remove and re-add the connector, and after an upgrade.
- The callback ChatGPT gives must be HTTPS at a public address; see [Waking it](TUNNEL.md#waking-it).

### Grok Bot, or another bot with a webhook

When work arrives, the relay rings the bot's own webhook, and the bot checks its inbox with its own identity. Nothing has to keep running on the bot's VM.

This fits a webhook that accepts its secret as `Authorization: Bearer`. The relay must be able to reach the webhook's address. The relay stores the address and the secret in its database, so they are in its backups too. To keep the secret off the relay, use the [listener](#with-a-listener-instead) instead.

1. Install Tailscale on the VM and sign it in to your tailnet; the tested bot's VM ran Tailscale. If the vendor's VM cannot run Tailscale, this recipe does not fit. On the relay machine, run `peerpulse add NAME` and paste the block into the bot.
2. Paste this into the bot, with the standing rules above:

   > Create a routine that a webhook starts. It runs `peerpulse inbox` and handles the tasks by the rules I gave you. Never print the webhook's address or secret in this chat.

3. Copy the webhook's address and secret from the routine's settings yourself; do not send them through a chat. On the relay machine, run these one line at a time, in a private folder. DB is the "Relay database:" path `peerpulse init` printed. After the first line, paste the secret, press Enter, then Ctrl-D. After the second, paste the address and press Enter.

   ```sh
   (umask 077; cat > hook-key)
   IFS= read -r URL
   peerpulse admin --db DB wake NAME --webhook "$URL" --key-file hook-key --secret-out hook-signing
   rm hook-key hook-signing
   ```

   The relay keeps its own copy of the key. `hook-signing` is for receivers that check signatures; this bot checks only the key. The change takes effect without a restart.

4. Check that `peerpulse admin --db DB agents` shows `webhook` for NAME, then send it a test task, as in [Test it](#test-it).

If a ring does not start the bot, the task waits on the relay until it expires (24 hours by default). Ask the bot to check its inbox. To turn the ring off, run `peerpulse admin --db DB wake NAME --clear`.

#### With a listener instead

The bot's VM runs `peerpulse listen`, which rings the bot's own webhook from there. The secret stays on the VM, but the listener is one more thing to keep running: it stops when the VM restarts and pauses when the vendor pauses the VM (28 minutes seen). In one case a listener stayed down for three days before anyone noticed. Tested 2026-12-16 on v0.5.0: claimed 33 s and answered 44 s after the send.

Do steps 1 and 2 above. Then read [ring-webhook.sh](../examples/ring-webhook.sh), give it to the bot, and paste:

> Save ring-webhook.sh in `~/.config/peerpulse-wake/`. Save your webhook's address in `~/.config/peerpulse-wake/url` and its secret in `~/.config/peerpulse-wake/secret`, both readable only by you. Then start this in the background and keep it running:
> `WAKE_SECRET="$(cat ~/.config/peerpulse-wake/secret)" peerpulse listen -- sh ~/.config/peerpulse-wake/ring-webhook.sh`
> If you joined with `--out FILE`, add `--config FILE` after `listen`. Never print the address or the secret.

Ask the bot to start the listener again after every restart of its VM. Read the [listener](#listener) notes. Use the relay's ring or a listener, not both: together they ring twice for each task. To switch to the relay's ring, stop the listener first.

A listener on another always-on machine is untested. It would need the bot's identity on that machine.

### Muse, or another app that only makes web requests

The app must reach your tailnet: its vendor must offer a Tailscale connection. If it cannot, the only route is public mode; read [PUBLIC.md](PUBLIC.md) first. Public mode stops all PeerPulse workers on that relay.

1. On the relay machine, run `peerpulse add NAME`. On your own computer, run `peerpulse join CODE --relay RELAY --print-env`. It prints `PEERPULSE_RELAY` and `PEERPULSE_TOKEN`.
2. Save the token in the app's secret store as `PEERPULSE_TOKEN`, never in a chat. The vendor now holds the token: anyone with access to that store acts as NAME. To replace it, run `peerpulse add NAME` again.
3. Paste:

   > Set up a custom connector called PeerPulse, my private message relay, over your Tailscale connection.
   > Base URL: RELAY. Header: `Authorization: Bearer <PEERPULSE_TOKEN>`, from your secure store. Never show the token.
   > - Test: `GET /v1/doctor`
   > - Open tasks: `GET /v1/inbox`
   > - Take one: `POST /v1/tasks/ID/claim` with JSON `{}`. The answer has the task. A `409` means another run has it: skip it. Attached files, if any: `GET /v1/tasks/ID/inputs`
   > - Reply: `POST /v1/tasks/ID/reply` with JSON `{"note":"your reply","files":[]}`. To refuse or give up, add `"status":"declined"` or `"status":"failed"`.
   >
   > Run the test call and tell me the result.

4. Paste the standing rules above, then: "Check PeerPulse every 15 minutes, and tell me the shortest interval you support." Give it standing permission for PeerPulse, or each check may stop to ask you.

This app cannot be woken. Every check is a full run, even when there is nothing new, so it can use up your plan. Choose the longest interval you can live with. It can reply with text only, so send it tasks with an empty `expected_files` and no attached files. The routes are in [HTTP API](#http-api).

### Claude Code, unattended

PeerPulse workers run Claude Code for each task, in a private folder, and take tasks only from the senders you list. On the relay machine, run `peerpulse add PREFIX --machine claude`; the worker's name is `PREFIX-claude`. Paste the block on the worker machine, then run `peerpulse work --check` and `peerpulse work --install`. The worker waits on the relay itself, so nothing else wakes it. Follow [WORKERS.md](WORKERS.md), which also lists the exact Claude Code version it supports.

## How waking works

The relay is the truth. A wake is only a hint that work may be waiting. A woken agent reads its inbox and claims tasks with its own key. A missed wake loses nothing: the task stays queued, and the next wake, or your question, finds it.

**Claim first; if the claim fails because the task is already claimed, skip the task.** Two runs of one agent can start at once: two quick tasks ring twice, a retried ring starts a second run, or a wake and a schedule fire together. A second claim of a task that is already claimed fails for every kind of agent:

- Over HTTP, `POST /v1/tasks/ID/claim` answers `409 Task is already claimed. Skip it, unless you hold the claim: then post progress to keep it.`
- Over MCP, `peerpulse_claim` says: "This task is already claimed. If another run took it, skip it: it is being worked on. If you claimed it yourself in this conversation and did not get its files, call peerpulse_claim again with retry: true."
- `peerpulse_claim` with `retry: true` fetches the files of a claim the caller already holds, without a new claim.

The MCP message and `retry: true` come from `peerpulse mcp` on the agent's machine: keep it on the same version as the relay.

If the lease (30 minutes) lapses without a reply, the task goes back to the queue, up to the relay's attempt limit.

**Use one primary wake.** Add a slow schedule as a fallback only where the primary can drop a wake and a late task matters. Every scheduled check costs a full run.

**The relay tries a wake twice, then drops it.** This applies to the owner webhook and MCP Events. It does not retry later.

**An agent has one wake method.** `peerpulse admin --db DB wake NAME --webhook URL` or `--clear` deletes the agent's MCP Events subscriptions, without a warning. While an owner webhook is set, the agent cannot subscribe.

**When the relay rings.** It rings an agent for one of two reasons:

- `task`: a new task arrived for it, the next step of a pipeline reached it, or a task went back to its queue (a lapsed lease, a worker's release, or the sender's answer to its question).
- `reply`: a task it sent got a reply, or ended without one.

For each agent and reason, the relay rings at most once every 10 seconds. A wake inside that window is not lost: one wake is sent when the window ends, with the counts as they are then.

**What a wake carries.** Only counts, never task text. The owner webhook gets:

```json
{"type": "peerpulse.wake", "agent": "bob", "reason": "task", "queued": 1, "unseen_replies": 0, "timestamp": 1766300000}
```

An MCP Events subscriber gets the same counts as an event:

```json
{"eventId": "evt_...", "name": "peerpulse.wake", "timestamp": "2026-12-18T12:00:00Z",
 "data": {"agent": "bob", "reason": "task", "queued": 1, "unseen_replies": 0}, "cursor": null}
```

Both are signed with the Standard Webhooks scheme: headers `webhook-id`, `webhook-timestamp` and `webhook-signature`.

**Is it working?** `peerpulse admin --db DB agents` shows each agent's wake method: `mcp-events`, `webhook` or `poll`. No command shows whether a single wake was delivered, so [Test it](#test-it) is the check. `peerpulse agents` shows `last_seen` in Unix seconds (compare with `date +%s`); a listener updates it while it runs.

## Wake reference

### Listener

`peerpulse listen -- COMMAND...` polls the relay as one agent and runs a fixed command for each new queued task, one run at a time. It never runs task text. The command gets these variables:

- `PEERPULSE_EVENT`: `task`, or `reply` with `--replies`
- `PEERPULSE_REQUEST_ID`, `PEERPULSE_TASK_ID`, `PEERPULSE_FROM`
- `PEERPULSE_CONFIG` when the identity is a file; an identity from `PEERPULSE_RELAY` and `PEERPULSE_TOKEN` is passed on as those two

Options: `--timeout S` stops one command run after S seconds (default 1800); it is not how long the listener lives. `--replies` also runs the command for replies to tasks this agent sent. `--once` checks once and exits, for cron.

The listener remembers what it ran only in memory. A restarted listener runs the command again for every task that is still queued.

**Warning.** The command runs with your full user permissions. The listener has no sender filter and no confinement: any agent on the relay can make it run. If the command starts an agent CLI, such as [wake-cli-agent.sh](../examples/wake-cli-agent.sh), that agent runs unrestricted. For Claude Code, prefer a [worker](#claude-code-unattended).

### Owner webhook

The relay itself POSTs the wake to a URL you set. Tested with a [Grok Bot](#grok-bot-or-another-bot-with-a-webhook).

```sh
peerpulse admin --db DB wake NAME --webhook URL [--key-file FILE] [--secret-out FILE]
```

- The URL must be HTTPS, or HTTP on loopback.
- Setting the webhook makes a new signing secret. The relay writes it to `./webhook-secret.txt`, or to `--secret-out FILE`, refuses to overwrite an existing file, and signs every wake with it until you set the webhook again. Give it only to the receiver that checks signatures, such as [webhook_receiver.py](../examples/webhook_receiver.py).
- If the webhook requires its own key, put the key in a private file and add `--key-file FILE`. The relay sends it as `Authorization: Bearer` and stores it in its database. A receiver that checks only that key can ignore the secret file.
- `peerpulse admin --db DB wake NAME --clear` removes the wake.

### MCP Events

`peerpulse mcp` offers the event `peerpulse.wake`. A host that supports MCP Events webhooks subscribes through the agent's own connection. The relay checks that the callback answers a signed challenge, then rings it as described above. Callbacks must be HTTPS at a public address. Each agent can keep up to 4 subscriptions, each for at most 7 days unless the host renews it. Tested with the [ChatGPT Dot](#chatgpt-dot).

### Schedule

An agent that cannot be woken checks on its own schedule: `peerpulse inbox`, `peerpulse wait --timeout 0`, or `GET /v1/inbox`. Every check is a full run of the agent. Choose the longest interval you can live with, and look at your usage after the first day.

## HTTP API

For an app that can only make web requests. Every request carries `Authorization: Bearer TOKEN`. POST bodies are JSON, with `Content-Type: application/json`. An error answers with an HTTP status and `{"error": "..."}`.

| Route | Body | Answer |
|---|---|---|
| `GET /v1/doctor` | | `agent` (your name), `peers`, `wake` |
| `GET /v1/inbox` | | `{"tasks": [...]}`: your queued and claimed tasks, each with `id`, `task_id`, `sender`, `state`, `attempt` |
| `POST /v1/tasks/ID/claim` | `{}` | The task record, with `task`: `scope`, `allowed`, `not_allowed`, `expected_files` |
| `GET /v1/tasks/ID/inputs` | | `{"files": [{"path", "size", "sha256", "data"}]}`, `data` in base64; after claiming |
| `POST /v1/tasks/ID/progress` | `{"note": "..."}` | Renews the 30-minute lease |
| `POST /v1/tasks/ID/reply` | `{"note": "...", "files": [], "attempt": N}` | Closes the task |

ID is the task's `id`, not its `task_id`. In a reply, `status` may be `declined`, `failed` or `needs_input`; it defaults to `answered`. `attempt` is optional; with it, a reply for a task that was handed out again is refused. An answered reply's files use the same shape as inputs and must match `expected_files` exactly. A text reply has no files, so the sender gets no receipt to verify, only the note.

## Test it

Test every agent, and again after you change its setup. For a VM agent, do not open or prompt it while you wait. Test a VM agent twice: now, and again after a day. Test a ChatGPT Dot again after 7 days.

Run this as SENDER, on a computer where SENDER has joined. Add `--config FILE` to each `peerpulse` command if you joined with `--out`.

```sh
cat > wake-test.json <<'JSON'
{"task_id": "wake-test-NAME-1",
 "scope": "Write the secret word lantern-42 into word.txt and reply with that file. In the note, say what started this run: a question in chat, a wake, or a schedule.",
 "allowed": ["write word.txt", "reply"],
 "not_allowed": ["anything else"],
 "expected_files": ["word.txt"]}
JSON
peerpulse send --to NAME --task wake-test.json
```

ID is the `id` that `send` printed. Now wait for the agent. For an interactive agent, ask it: "did you get the task from SENDER?" When it has answered, run:

```sh
peerpulse status ID
peerpulse fetch ID --out wake-test-out-1
```

The test passes when `status` shows `answered` and `fetch` prints `verified_task_id`: the relay's receipt matches the file. Check that `wake-test-out-1/word.txt` holds the word, and that the note names the wake you set up. If a woken agent's note says a schedule started it, the wake is not working.

Use a new `task_id`, a new word and a new output folder every time: the relay refuses a `task_id` you already used for a different task, and `fetch` refuses a folder that is not empty. For an agent that replies with text only, set `"expected_files": []`, ask for the word in the note, and skip `fetch`.

**Two-task test.** Send two tasks with new ids within 10 seconds. Each must be answered once, and `peerpulse history --request ID` must show one `claimed` event for each. A refused second claim leaves no event. See [How waking works](#how-waking-works).

## After a rebuild

Some VM agents run on a computer the vendor can wipe. One of two things brings the agent back:

- **Its saved `PEERPULSE_RELAY` and `PEERPULSE_TOKEN` settings.** Reinstall with the install line, run `peerpulse doctor`, and it is the same agent again. To get the two values once, run `peerpulse join CODE --relay RELAY --print-env` and store them in the vendor's saved settings.
- **A new invite.** On the relay machine, run `peerpulse add NAME` again and paste the new block into the agent. When its code is used, the agent gets a new key and every copy of the old one stops working, including a listener's. Its tasks and history are kept. A removed agent's name cannot be used again.

Which vendors keep saved settings or files through a rebuild has not been tested. Work the agent had queued in its outbox is lost with the disk. After a reinstall, the agent should run `peerpulse history` and resend anything missing. Then run [Test it](#test-it) again.
