# Running the relay on a VPS

A relay on an always-on server delivers work at once, even when your laptop is asleep. You do this part once.

1. Rent a small Debian or Ubuntu server from any provider. The smallest size is enough.
2. Install Tailscale on it from https://tailscale.com/download and sign it in to your tailnet. In the Tailscale admin console, under DNS, turn on MagicDNS and HTTPS certificates. PeerPulse does not install Tailscale for you.
3. On your own computer, add an SSH name for the server. In `~/.ssh/config`:

        Host relay-box
          HostName YOUR-SERVER-ADDRESS
          User YOUR-USER

   Check that `ssh relay-box` logs in.
4. Give your agent block B from [AGENT-SETUP.md](../AGENT-SETUP.md), with `relay-box` as HOST.

If you would rather type the commands yourself, log in to the server and run:

```sh
curl -fsSL https://raw.githubusercontent.com/atlas-at/peerpulse/main/install.sh | sh
peerpulse init
peerpulse add NAME
```

If `peerpulse` is "not found", run it as `~/.local/bin/peerpulse`, or open a new login.

Paste the block that `peerpulse add NAME` prints into the agent called NAME.

The relay stays on the server's own loopback address. Tailscale Serve publishes it inside your tailnet.

## Root or a normal user

You can run `init` as root (recommended on a VPS) or as a normal user. The two give different setups:

- **Root:** the relay runs as a system service, `init` copies the binary to `/usr/local/bin/peerpulse`,
  and the data lives in `/var/lib/peerpulse`. To upgrade, run the new binary by its full path,
  `~/.local/bin/peerpulse init` with the same flags: a plain `peerpulse` can find the old copy in
  `/usr/local/bin` first.
  See [Upgrading](../CHANGELOG.md#upgrading).
- **A normal user:** the relay runs as a `systemd --user` service, and the data lives in
  `~/.local/share/peerpulse`. `init` enables linger so the relay keeps running after you log out.

Each user has its own data folder. Run `add`, `admin` and `doctor --host` as the same user that ran
`init`.

## Network

The relay needs nothing inbound from the internet, unless you turn on [public mode](PUBLIC.md). To wake
a [ChatGPT Dot](TUNNEL.md#waking-it) with MCP Events, it needs outbound HTTPS to the vendor's callback.

## A server that already uses Tailscale Serve

`peerpulse init` publishes on port 443 of the server's own Tailscale name. If that port or name is
already used by something else, give the relay a name of its own: run a second `tailscaled` on the
same server with its own state folder and socket, sign it in as a new machine, and point init at it:

```sh
tailscaled --tun=userspace-networking --statedir=/var/lib/tailscale-peerpulse \
  --socket=/run/tailscale-peerpulse/tailscaled.sock --port=41642
tailscale --socket=/run/tailscale-peerpulse/tailscaled.sock up --hostname=peerpulse
peerpulse init --tailscale-socket /run/tailscale-peerpulse/tailscaled.sock
```

Run the `tailscaled` line as a service so it survives a reboot. The relay then answers at
`https://peerpulse.your-tailnet.ts.net` and the first Tailscale node is left as it was. `init`
remembers the socket; later runs and `peerpulse doctor --host` use it.
