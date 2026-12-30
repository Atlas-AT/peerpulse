# Workers: `peerpulse work`

`peerpulse work` runs the Claude Code already installed on a machine as a restricted PeerPulse worker. A worker takes a task from the relay, does it in a private work folder, and replies with the files the task asked for. Nothing runs until you have checked it.

Status: see [Pick your agent](AGENT-GUIDE.md#vm-agents-they-run-on-their-own-vm). The tests were supervised live runs on a real account, on macOS and on Linux (Ubuntu 24.04 under systemd). Windows is unsupported for `work`.

Supported vendor versions: Claude Code 2.1.318 exactly (`claude --version` must print `2.1.318 (Claude Code)`). Any other version, older or newer, is refused before a run, so upgrading Claude Code stops the worker until a PeerPulse release verifies the new version. Codex workers are disabled in this release (see below).

## Set up with one invite

On the relay machine:

```sh
peerpulse add PREFIX --machine claude[,claude:LABEL]   # prints one block to paste on the worker machine
```

The `--machine` list takes 1 to 8 entries, separated by commas. Each entry is `claude` or `claude:LABEL` (LABEL: lowercase letters, digits or dashes) and becomes one worker, named `PREFIX-claude` or `PREFIX-claude-LABEL`. For example, `peerpulse add laptop --machine claude` creates `laptop-claude`. A name that is already joined, or that belonged to a removed agent, is refused. The list also accepts `codex`, but Codex workers are disabled (see below).

On the worker machine:

```sh
peerpulse work --join CODE --relay URL --from alice,bob --model laptop-claude=claude-sonnet-5-5 [--repo LABEL=PATH]
peerpulse work --check             # every run needs a passed check
peerpulse work --install           # run as a user service (launchd or systemd --user)
```

On Linux, run `work --install` as a normal user, not root: it refuses root. On a server you log out of, run `sudo loginctl enable-linger USER` first, or the worker stops when you log out.

Each Claude worker needs `--model AGENT=MODEL` with a full model ID (the invite lists one per Claude worker). An alias such as `sonnet` is refused before the code is used. The CLI learns which workers are Claude's only by redeeming the code, so a join that leaves a Claude worker out still uses the code; that worker is saved but never runs (a Claude worker whose model does not start with `claude-` is never ready, and its check refuses before any model call), and you have to remove it and invite the machine again.

Other commands: `work --list` (per worker: vendor, version, check status, exact argv, env names, last probes, and the refusal if its relay is in public mode), `work --set AGENT --from a,b | --timeout 30m | --allow-shell=false`, and plain `work` to serve every checked worker in the foreground. Unchecked workers are skipped. The default timeout is 20 minutes, at most 60.

## Public-mode relays are refused

Workers run only on a private relay. `work --join` asks the relay before it redeems the code and refuses a relay in public mode, or one whose mode it cannot confirm; the code is then not used. `peerpulse work` does not serve a worker whose relay reports public mode: it logs `the relay is in public mode (reachable from the internet), and workers refuse public-mode relays` and the other workers keep running. If the relay's mode cannot be read (say, the relay is briefly unreachable), the worker claims nothing until the mode reads as private again, and is not dropped. There is no override.

## Who may send

Default deny. A worker accepts tasks only from the senders in its `--from` list. Each worker takes at most 6 tasks per sender in any rolling hour; more are declined ("This worker's hourly limit for this sender is reached. Try again later."), not queued. The count is kept in memory and resets when `peerpulse work` restarts. A pipeline (`peerpulse send --then ...`) is authorized against the pipeline's original sender, never against the previous step's worker, so a worker cannot widen who may reach the next one.

## The check

- Every run needs a passed `peerpulse work --check`. It records the vendor binary's path, size, modification time and SHA-256. If the binary changes, only that worker stops. It stays stopped until you check it again and restart `peerpulse work` (or its service).
- Run `--check` with the service stopped. Changing the shell, model or auth setting needs a new check.
- Claude's check spends one model call (two with `--allow-shell`) and asks first. `--yes` skips the question, not the notice.
- The canary asks the model to read two synthetic secrets; Claude Code's restricted mode must deny both reads. A model that declines to try leaves the check BLOCKED ("not attempted counts as failed"), never passed.
- Each check replaces `state/AGENT.check-diag.jsonl` in the worker config folder (mode 0600, at most 256 KiB), and `--check` prints its path. It holds, per stream event, only chosen fields: the init's model, tools, permission mode, MCP server count and plugin names; assistant text and tool names, ids and paths; tool result errors and text; the result's subtype, turns, stop reason and permission denials; other system events' subtype and models; and how the run ended (exit status, timeout, cancel or a failed check). Text is clipped to 2 KiB. Canary secrets, tokens, keys, session and request ids, emails and account fields are left out or redacted. `--check` and `--list` show `model_resolved`, the full model ID the init reported.
- Interrupting a check (Ctrl-C, SIGTERM, or closing its terminal, SIGHUP) stops claude's process group and removes the run and canary folders, and the remaining workers are not checked. Under `nohup` (SIGHUP ignored) a hangup changes nothing, for a check or for serving. Before each check, folders an earlier interrupted check left behind are removed as `peerpulse work` does at start.
- A check passes only if its processes were confirmed stopped and its run folder removed. Otherwise it is BLOCKED with the error, and a run folder whose processes may still live is kept for that cleanup. Before it runs anything, a check removes any earlier result for that worker, so a check that fails, is interrupted or cannot be saved leaves the worker unchecked. If that result or the earlier diagnostics cannot be removed, or the check is cancelled before it starts, nothing runs and the earlier result stays.

## Claude Code

- By default it has file tools only: Read, Write, Edit, Glob and Grep. Claude Code's `--restricted` mode confines them to the run's work folder. The vendor CLI enforces this, not PeerPulse, and there is no OS sandbox underneath; the check's canary tests that the vendor denies reads outside the run.
- It has no web or shell tools: a run whose startup report lists WebFetch, WebSearch, Task, Agent or Skill is killed. PeerPulse puts no network restriction on the Claude Code process itself, which talks to Anthropic's API.
- It gets an allowlisted environment: PATH, HOME, LANG and LC_* from yours, plus the run's TMPDIR, TERM=dumb, GIT_CEILING_DIRECTORIES, PP_RUN, DISABLE_AUTOUPDATER=1, USER and the auth variable if one is set. HOME is real, so Claude Code reads its own login from it.
- The CLI's startup report is verified on its first event: tools, no MCP servers, permission mode, built-in plugins against a per-version verified set, and the model. Any mismatch, or a silent model switch, kills the run at once, with no shutdown grace, and discards it. The check cannot run before the task text reaches the vendor, only before the model acts.
- Organisation-managed Claude settings on the machine block runs.
- Model names must be full IDs (`claude-...`). Aliases are refused: the init reports the full ID, and the init check compares it exactly.

## `--allow-shell`

Off by default. It currently cannot pass the check: one probe needs your consent to mark shell rc files, and shell probes are model-run evidence, not proof. Authentication with `setup-token` is gated on the same probes, so it is unavailable too.

## Codex

Codex workers are disabled in this release: their check cannot pass. The adapter is present but refuses to run unless gpt-5.5 without code mode is in the account's model catalog. It also refuses when `~/.codex/AGENTS.md` or `~/.codex/config.toml` contain anything but comments and blank lines. It is unavailable on accounts whose models all require Codex's code-mode host. Its check also cannot pass yet for a second reason: the probe that marks shell rc files needs your consent, so it fails closed, as for `--allow-shell`.

## Repo workers

A worker started with `--repo LABEL=PATH` works on a private snapshot of the commit at HEAD; uncommitted and untracked changes are not included. Your repository is never written: PeerPulse only reads it, with hooks, fsmonitor, transports, automatic maintenance and global/system git config turned off, and no filters run.

- Vendor instruction and config files are not copied: any `CLAUDE.md`, `CLAUDE.local.md`, `AGENTS.md`, `AGENTS.override.md` or `.mcp.json` file, and any `.claude/`, `.codex/`, `.agents/` or `.peerpulse/` folder, at any depth, in any letter case.
- A repo is refused if it has any git filter, `export-subst`, gitlinks, outward or ambiguous symlinks, case-colliding names, or more than 500 MiB.
- Files marked `export-ignore` are absent from the snapshot.
- New files are left out of the patch only when a `.gitignore` already in HEAD ignores them (build output). The model's own `.gitignore` edits and new `.gitignore` files appear in the patch and hide nothing.
- Patches are never applied. The reply carries the patch and lists risky paths for you to review: new or retargeted links, new executables, submodules, the vendor files above, `.gitattributes`, `.gitmodules`, `.pre-commit-config.yaml`, and anything under `.github/` or `.husky/`, in any letter case.
- Git work has a 5-minute limit. Git 2.40 or newer is required.
- A file-only Claude worker (no `--allow-shell`) can add and edit files but has no tool that deletes or renames one, so a task that needs a deletion comes back without it. The patch itself carries deletions when they happen.
- The reply note is written by the worker, not the model. Check the patch against the task; a part the model could not do is not reported in the note.

## Delivery

Execution is at-least-once: a run may repeat after a crash. Replies are fenced by attempt, so a stale attempt cannot overwrite a newer one. Make tasks safe to run twice.

## Limits

- A process that escapes its process group with `setsid` and that no detector finds can outlive Stop. It is limited only by the vendor's own restrictions, and it may still change files in the run folder before they are collected.
- If `peerpulse work` itself is killed abruptly (SIGKILL, crash), the vendor process it started keeps running until a new `peerpulse work` starts and its recovery kills the run and releases the task. As an installed service on macOS (launchd) that took about 7–10 s in live trials; under systemd the unit's cgroup kills it at once. A foreground `peerpulse work` that is not restarted leaves it running until you start it again, so run workers as the installed service. Its reply is never accepted either way: the attempt is fenced.
- The binary is hashed, then executed by its path, so a swap in between would run unchecked. Only someone who can write the binary or one of its folders can do that, and the run cannot: its writes are confined to the run's folders. Keep the vendor binary and every folder above it writable only by you (the native installer's `~/.local/share/claude/versions` is).
- Stop signals the run's process group by its id. Once every member has exited and been reaped, that id is free, so in principle a signal sent right then could reach a new group of yours that took it. That needs the system to cycle through every process id (about 100,000 on macOS) and reuse that one within milliseconds, or a few seconds if an escaped process still holds the run's output. It is not a practical risk, and a run without a shell cannot start processes to try.
- Workers are for your own agents and a small trusted team. Treat task text and files as data, as everywhere in PeerPulse.

See [SECURITY.md](../SECURITY.md) for the threat model.
