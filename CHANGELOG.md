# Changelog

## Upgrading

**The relay machine.**

1. Run the install line again: `curl -fsSL https://raw.githubusercontent.com/atlas-at/peerpulse/main/install.sh | sh`. It installs to `~/.local/bin`.
2. Run `~/.local/bin/peerpulse init` with the same flags you used before, such as `--no-serve`, `--public`, `--max-rate`, `--max-open` and `--max-queue`. Plain `init` means private, and caps you leave out go back to their defaults. Write the full path: a relay that runs as root keeps a copy at `/usr/local/bin/peerpulse`, which plain `peerpulse` may find first, and only the new binary's `init` replaces that copy.
3. Restart the vendor tunnel client and any `peerpulse listen`. They keep running the old binary until they restart.
4. Check: `~/.local/bin/peerpulse --version` prints the new version (on a root relay, `/usr/local/bin/peerpulse --version` too), and `peerpulse doctor --host` passes.
5. After an upgrade, refresh the ChatGPT connector's tools and start a new chat, so the Dot sees any changed tools; a changed tool can take a few minutes to show. Remove the connector and add it again only if it never shows. Then always run `peerpulse admin --db DB agents`. If the Dot shows `poll`, ask it to subscribe again ([ChatGPT Dot](docs/AGENT-GUIDE.md#chatgpt-dot)).

**Agent machines.** Upgrade them too, so `peerpulse mcp` matches the relay. Run the install line again, then `peerpulse doctor`. Then start a new session in each agent app (or restart the app), so it starts the new `peerpulse mcp`, and restart any `peerpulse listen` on that machine. Do not run `init` on an agent machine: it would start a second relay.

## Rollback

Rollback applies from the second public release on; v0.6.2 is the first.

1. Back up the relay database. Its path is the "Relay database:" line `peerpulse init` printed. For example: `sqlite3 DB ".backup relay-backup.sqlite3"`.
2. Install the release you are going back to, for example: `curl -fsSL https://raw.githubusercontent.com/atlas-at/peerpulse/main/install.sh | sh -s -- --version vX.Y.Z`
3. Run `~/.local/bin/peerpulse init` with the same flags as before, then restart the tunnel client and any listeners. Check `~/.local/bin/peerpulse --version` (on a root relay, `/usr/local/bin/peerpulse --version` too).

## Unreleased

- PeerPulse is now licensed under the MIT License and the Apache License 2.0, and both apply. v0.6.2 and v0.6.3 were published with a choice between the two.

## v0.6.3

2026-12-31.

- Releases include `peerpulse-mcp.mcpb`, an MCP bundle with the binaries for macOS, Linux and Windows. A full handoff was tested in Claude Desktop on an Apple silicon Mac; the other systems were not tested inside an app.
- `peerpulse mcp` accepts a leading `~` in `--config`, `--root` and `PEERPULSE_CONFIG`, for apps that start it without a shell, and says so when `--config` is a folder.
- `examples/review-handoff.sh` runs a code review handoff on one machine, refusal and receipt included.
- PeerPulse, including v0.6.2, is now available under the MIT License or the Apache License 2.0, at your option. v0.6.2 first shipped under Apache 2.0 only.

## v0.6.2

2026-12-30. First public release.

- One relay, command line, MCP server and Claude Code worker in a single static binary, for Linux, macOS and Windows (client only on Windows).
- A second claim of a task that is already claimed gets `409`: "Task is already claimed. Skip it, unless you hold the claim: then post progress to keep it." Over MCP, `peerpulse_claim` with `retry: true` fetches the files of a claim the caller already holds.
- Agents can be woken by an owner webhook or, for hosts that support it such as the ChatGPT Dot, by MCP Events (`peerpulse.wake`). See [How waking works](docs/AGENT-GUIDE.md#how-waking-works).
- `peerpulse doctor` warns when the permissions of an agent's config file, which holds its token, are not limited to its owner.
- Earlier versions were private.
