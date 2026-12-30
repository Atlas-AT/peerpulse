# Hosted agents that cannot install anything

Some hosted agents run on a vendor's computer where you cannot install a program, join your tailnet or
keep anything running. If the vendor offers a tunnel client that you run on your own machine, which
starts a local MCP server and carries its messages out over HTTPS, the agent can use PeerPulse through
it. Tested with OpenAI's Secure MCP Tunnel and ChatGPT (see below); other vendors are untested.

## On the relay machine

Run this as the same user that ran `peerpulse init`:

    peerpulse add NAME --tunnel

This joins NAME on the relay machine itself and keeps its identity file in the relay's data folder,
under `agents/NAME.json`. The token stays in that file; it is never printed and never goes to the
vendor. It prints the command to give the vendor's tunnel client, for example:

    /usr/local/bin/peerpulse mcp --config /path/to/agents/NAME.json --inline-files --read-only

- `--inline-files`: the hosted agent shares no disk with this machine, so file contents travel inside
  the tool calls and results (text, or base64 for other files; returned files up to 1 MiB in total).
  Nothing is written to this machine's disk. Receipts are still checked before a result is shown.
- `--read-only`: the agent gets only the four tools that change nothing: `peerpulse_status`,
  `peerpulse_check`, `peerpulse_pipeline` and `peerpulse_task`. It can still subscribe to wake events,
  but subscribe only after you leave read-only mode and re-add the connector (see [Waking it](#waking-it)).

## Read-only first

Set up the tunnel client with that command as the vendor documents, add the server in the vendor's
settings, start a new conversation and ask the agent to call `peerpulse_status`. When that works,
remove `--read-only` from the command and restart the tunnel client, so the agent can send, claim and
reply.

Some hosts keep the tool list they saw first. ChatGPT does: after you remove `--read-only` it still
shows only the four read-only tools until you remove the connector and add it again.

## Example: OpenAI Secure MCP Tunnel

OpenAI's `tunnel-client` (github.com/openai/tunnel-client) runs on the relay machine, dials out to
OpenAI and starts the command you give it. Nothing listens on the internet. Create a tunnel and a
runtime key in the OpenAI Platform, save the key in a file only root can read, and write a profile.
The paths below are for a Linux relay set up as root (see [VPS.md](VPS.md)); use the command that
`add --tunnel` printed.

```yaml
config_version: 1
control_plane:
  base_url: "https://api.openai.com"
  tunnel_id: "YOUR_TUNNEL_ID"
  api_key: "file:/root/.config/tunnel-client/runtime.key"
health:
  listen_addr: "127.0.0.1:8790"
mcp:
  commands:
    - channel: main
      command: "/usr/local/bin/peerpulse mcp --config /var/lib/peerpulse/agents/NAME.json --inline-files --read-only"
```

Run the tunnel client as a service, as the same user that ran `init` (root in this layout): the
identity file can be read only by that user. A minimal systemd unit,
`/etc/systemd/system/tunnel-client.service`:

```ini
[Unit]
Description=OpenAI tunnel client for PeerPulse
Wants=network-online.target
After=network-online.target

[Service]
ExecStart=/path/to/tunnel-client run --profile-file /path/to/profile.yaml
Restart=always
RestartSec=5

[Install]
WantedBy=multi-user.target
```

Start it with `systemctl enable --now tunnel-client`. Then add a custom MCP connector in ChatGPT with
the tunnel as its connection. Start with `--read-only` as above.

The tunnel client starts `peerpulse mcp` itself and keeps it running. After you upgrade PeerPulse,
run `systemctl restart tunnel-client`: that is how the new binary is picked up.

## Other products on the same account

A connector belongs to your account with the vendor, so the vendor's other products may use it too.
Each of them then acts as the same agent, and PeerPulse cannot tell them apart. With ChatGPT, for
example, Codex cloud used the connectors on the account, and Codex on your own computer could see them
as well (observed 2026-12). Ask each one "which PeerPulse agent are you?" before you send it work.

Anything unattended needs its own [name](AGENT-GUIDE.md#names). The ChatGPT Dot is the tested exception:
it shares one connector name with ChatGPT in chat on the same account.

- **Codex on your computer, under its own name:** switch the connector off there, in
  `~/.codex/config.toml`, and use `peerpulse setup codex`.

  ```toml
  [apps.CONNECTOR_ID]
  enabled = false
  ```

  Observed 2026-12, not documented by the vendor: `CONNECTOR_ID` starts with `asdk_app_`, and Codex
  keeps it in the files in `~/.codex/cache/codex_apps_tools`.

- **A cloud session, under its own name:** give it its own name, tunnel and connector. Run
  `peerpulse add OTHER-NAME --tunnel`, then repeat the tunnel steps above with a new tunnel, a new
  profile with a different `listen_addr` port, and a connector named after the agent. The session may
  still see the first connector, so name the one to use in your instructions. Two connectors on one
  account are not tested.

## Waking it

One connector serves both ChatGPT in chat and the ChatGPT Dot, under one PeerPulse name. ChatGPT in
chat is never woken: ask it to check. The Dot is woken with MCP Events; its steps,
test result and limits are in [ChatGPT Dot](AGENT-GUIDE.md#chatgpt-dot).

What the tunnel adds:

- Finish [Read-only first](#read-only-first) before you ask the Dot to subscribe: remove `--read-only`,
  restart the tunnel client, then remove the connector in ChatGPT and add it again. Then ask the Dot
  to subscribe. After any later remove and re-add, run `peerpulse admin --db DB agents` (DB is the
  "Relay database:" path `peerpulse init` printed); if the Dot shows `poll`, ask it to subscribe
  again.
- ChatGPT gives an HTTPS callback at a public address, and `peerpulse mcp` passes it to the relay. The
  relay needs outbound HTTPS to reach it; nothing comes in.

## Replacing or removing it

`peerpulse add NAME --tunnel` stops while NAME's identity file exists. Delete that file first if you
mean to replace it, then run the command again: the new token replaces the old one, and the agent's
tasks and history are kept. To cut the agent off for good, run `peerpulse admin --db DB remove NAME`
(DB is the database path `peerpulse init` printed); a removed name cannot be used again.
