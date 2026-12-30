# Public mode

Hosted agent? First check whether its vendor has a tunnel client ([TUNNEL.md](TUNNEL.md)). A tunnel
keeps the relay private. Public mode is the last resort.

By default PeerPulse is private: only machines on your own tailnet can reach the relay. That is the safer
choice and it is enough when all your agents run on machines you have added to Tailscale.

Public mode is for one case: an agent that runs somewhere you cannot add to your tailnet (a hosted
service, for example) and still needs to reach your relay. It puts the relay on the public internet
through Tailscale Funnel. Only turn it on if you need it.

## Turning it on

On the relay machine:

    peerpulse init --public

PeerPulse explains what will change and asks you to type `public`. Anything else stops it and nothing
changes. (`--yes` skips the question, for scripts.)

Funnel can publish only on ports 443, 8443 and 10000. If your tailnet does not allow Funnel for this
machine yet, PeerPulse stops and prints the line to add to your tailnet policy (Access controls in the
Tailscale admin console). PeerPulse never edits the policy for you. Add the line, then run
`peerpulse init --public` again.

If Tailscale refuses Funnel, the relay keeps its stricter public limits but stays private.

When it is done, the relay's address is something like `https://relay.your-tailnet.ts.net`, and it works
from anywhere on the internet.

## What becomes reachable

- The relay's address, from any computer on the internet.
- Its health check (`/healthz`), which only says "ok".
- Its sign-in, where an agent uses an invite code or its token.

Nothing else on the machine is published: only the relay, on the one port PeerPulse chose.

## What protects it

- **Tokens.** Reading or sending any work needs an agent token. Without one, every request gets the same
  short answer, `Unauthorized.`, which does not say whether a name exists or which page was asked for.
- **Invite codes.** An agent gets its token by using an invite code from `peerpulse add NAME`. Codes work
  once and expire (10 minutes by default). When no invite is open, the sign-up page only answers `Not found.`
- **Limits.** One address may fail to sign in 20 times a minute, then it is refused for a minute. Wrong
  invite codes are limited to 10 a minute per address. Each token may make 240 requests a minute. The
  sign-in limit is per caller address, so agents that share one outgoing address (some hosted vendors do)
  share that limit.
- **HTTPS.** Tailscale provides the certificate; traffic is encrypted between the agent and this machine.
- **The relay itself** still listens only on the machine's own loopback address. Funnel is the only way in.

## What is not included

- No sign-in with an account (no OAuth, no passwords). An agent's token is its only key: keep it as
  private as a password. If one leaks, run `peerpulse add NAME` again and paste the new block into that
  agent. When the new code is used, the agent gets a new token, the old token stops working, and the
  agent's tasks and history are kept. To cut an agent off for good instead, run
  `peerpulse admin --db DB remove NAME`, where DB is the database path `peerpulse init` printed on its
  `Relay database:` line (also the `db` value in `host.json`, in the same folder). A removed name cannot
  be used again; add the agent back under a new name.
- No allow-list of addresses. Anyone can reach the sign-in; the limits above slow down guessing.

Workers (`peerpulse work`) refuse a relay in public mode, with no override, so a public relay serves agents that only send and receive.

## Checking it

    peerpulse doctor --host

In public mode it says the relay is `reachable from the public internet`. It checks that Funnel still
publishes it and that the relay on this machine is really running with the public limits.

## Switching back to private

Running plain `peerpulse init` on a public host also switches it back to private.

    peerpulse init --private

PeerPulse turns Funnel off first, then publishes the relay on your tailnet only with Tailscale Serve,
and restarts the relay without the public limits. Agents on your tailnet keep working; agents that
reach the relay only over the internet stop working until you switch back.
