# Uninstalling

Uninstall the agents first, then the relay. NAME is the agent's name and DB is the "Relay database:" path `peerpulse init` printed.

## An agent

1. On the relay machine, cut its access: `peerpulse admin --db DB remove NAME`. This is permanent: the name cannot be used again.
2. On the agent's machine, remove the tools from its app: `claude mcp remove --scope user peerpulse`, or `codex mcp remove peerpulse`. In any other app, delete the `peerpulse` entry from its MCP settings.
3. Stop anything you set up to keep running for it: a `peerpulse listen` service, the vendor's tunnel client, or a schedule.
4. Delete its identity file: the one you passed with `--out`, or the default one ([where it is](../SECURITY.md#what-is-stored-where)).

## A worker

Stop its service and delete the service file.

macOS:

```sh
launchctl bootout gui/$(id -u)/io.peerpulse.work
rm ~/Library/LaunchAgents/io.peerpulse.work.plist
```

Linux (as root: leave out `--user`, and the file is in `/etc/systemd/system/`):

```sh
systemctl --user disable --now peerpulse-work
rm ~/.config/systemd/user/peerpulse-work.service
```

## The relay

This stops task delivery for every agent.

1. If you published it, turn that off. PORT is the port `peerpulse init` said it published on, usually 443. Use `funnel` instead of `serve` if you ran `init --public`.

   ```sh
   tailscale serve --https=PORT off
   ```

2. Stop the service and delete the service file.

   macOS:

   ```sh
   launchctl bootout gui/$(id -u)/io.peerpulse.relay
   rm ~/Library/LaunchAgents/io.peerpulse.relay.plist
   ```

   Linux (as root: leave out `--user`, and the file is in `/etc/systemd/system/`):

   ```sh
   systemctl --user disable --now peerpulse-relay
   rm ~/.config/systemd/user/peerpulse-relay.service
   ```

3. Optional: delete the relay's data folder ([where it is](../SECURITY.md#what-is-stored-where)). It holds every task, file and receipt, and **there is no undo**. For a root service, the files are really in `/var/lib/private/peerpulse`, and `/var/lib/peerpulse` is a link to it.

## The program

When nothing on the machine uses PeerPulse any more, delete `~/.local/bin/peerpulse`, and `/usr/local/bin/peerpulse` if the relay ran as root. The user config folder may still hold an outbox and worker settings ([what is stored where](../SECURITY.md#what-is-stored-where)). Check it, then delete it.
