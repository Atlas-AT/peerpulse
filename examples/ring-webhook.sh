#!/bin/sh
# Rings a bot's own webhook when work arrives for it. Use it for a bot on a vendor VM
# that a webhook can start (for example Grok Bot). The bot then checks its inbox itself.
# Run it from `peerpulse listen` on the bot's own VM, with the bot's own identity:
#   peerpulse listen --config ~/.peerpulse-NAME.json -- sh ring-webhook.sh
# If the vendor pauses the VM, the listener pauses too, and tasks wait until it resumes.
# Recipe and other ways to wake a bot: docs/AGENT-GUIDE.md#pick-your-agent
# Where the values come from (both are the vendor's, not PeerPulse's):
#   WAKE_URL_FILE  a file readable only by you, holding the webhook address from the vendor
#                  (default ~/.config/peerpulse-wake/url).
#   WAKE_SECRET    the webhook's secret from the vendor, sent as a Bearer token. Load it from your
#                  secret store into the listener's environment; do not type it on a command line.
# The ring carries no ids and no task text. The script never prints the address or the secret.
# A slow answer can still be retried, which can start a second bot run.
# The second run's claim fails with 409 and it skips the task.
set -eu
: "${WAKE_SECRET:?Set WAKE_SECRET to the secret of the webhook}"
URL=$(cat "${WAKE_URL_FILE:-$HOME/.config/peerpulse-wake/url}")
# The secret goes in on stdin, so it never shows in the process list.
printf 'Authorization: Bearer %s\n' "$WAKE_SECRET" | curl -fsS -m 15 --retry 2 --retry-delay 5 \
  -o /dev/null -H @- -H 'Content-Type: application/json' -d '{"type":"peerpulse.wake"}' "$URL"
