// Package cli is the peerpulse command line.
package cli

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	p "github.com/atlas-at/peerpulse/internal/protocol"
	"github.com/atlas-at/peerpulse/internal/relay"
	"github.com/atlas-at/peerpulse/internal/worker"
)

const usage = `peerpulse: hand a task and files to another agent, get a verified result back.

Relay host:
  serve    --db PATH [--port 8787] [--lease S] [--expiry S] [--public]
           [--max-rate N] [--max-open N] [--max-queue N]
                                      run the relay on 127.0.0.1 (--public: stricter limits)
                                      caps in both modes, 429 past one: new tasks per sender a minute
                                      (120), open per sender (1000), queued per recipient (1000)
  admin    --db PATH invite NAME | agents | remove NAME | wake NAME --webhook URL [--key-file FILE] | --clear
  init     [--port N] [--relay-port 8787] [--no-serve] [--print] [--private | --public [--yes]]
           [--max-rate N] [--max-open N] [--max-queue N]  the relay service's caps (see serve)
           [--tailscale-socket PATH]  use a second tailscaled on this machine (its own name)
                                      run the relay as a service and publish it on your tailnet
                                      (--public: on the internet with Tailscale Funnel; docs/PUBLIC.md)
  init     --dir DIR [--agents a b]   local test database and configs
  add      NAME [--ttl S] [--tunnel | --machine HOSTS]  invite an agent (or a machine's workers) and print what to paste
                                      (--tunnel: join it here, for a vendor-hosted agent)
  doctor --host                       check the relay service and its published address

Plug into an agent:
  setup claude|codex|grok [--print]  register PeerPulse's tools with that agent (MCP)
  mcp [--root DIR]                    the MCP server those agents start (stdio)
      [--inline-files] [--read-only]  for a hosted agent behind a tunnel: file contents travel
                                      in the calls and nothing is written to this machine

Agent commands (identity: --config PATH, else PEERPULSE_RELAY + PEERPULSE_TOKEN,
  else $PEERPULSE_CONFIG, else the per-user default):
  join CODE --relay URL [--out PATH | --print-env]  redeem an invite code (--print-env: print
                                      PEERPULSE_RELAY/PEERPULSE_TOKEN for a host that keeps only settings)
  doctor [--peer NAME]                check the relay, identity and a peer
  send --to PEER[,PEER] --task FILE [--attach FILE] [--root DIR] [--expires-in S] [--dry-run]
       [--then PEER:TASK.json[:FILE,FILE]]...   chain up to 7 more steps; each step's result files
                                      become the next step's inputs, with previous-receipt.json.
                                      A colon separates the fields, so a task path or file name
                                      with a colon is refused; no group with --then.
  pipeline ID | pipeline cancel ID    show a pipeline I sent (the id is in the send answer), or stop it
  wait [--timeout 300]                block until work or a reply arrives (exit 2 = nothing)
  inbox | status ID | claim ID | progress ID NOTE | cancel ID | release ID --attempt N | answer ID TEXT
  reply ID --note TEXT [--attach FILE] [--status answered|failed|declined|needs_input]
  fetch ID --out DIR [--kind result|inputs] [--task-id ID]
  ack ID... | agents | history [--limit N] [--request ID] | group ID
  listen [--once] [--replies] [--timeout S] -- COMMAND...   run a fixed command when work arrives
  outbox                              count work saved while the relay was unreachable

Exit codes: 0 success, 1 failure, 2 usage error or nothing arrived, 3 saved in the outbox.
  send, reply, answer, cancel and ack are saved when the relay is unreachable
  and delivered, oldest first, by the next command that reaches it. progress, release and
  pipeline cancel are never saved: a stale one could renew or free a claim that is no longer yours.

Worker machine (Claude Code as a restricted worker; peerpulse work --help):
  work --join CODE --relay URL --from a,b   redeem a machine code from add --machine
  work --check [AGENT] [--yes] | --list | --set AGENT ... | --install
  work                                run every checked worker until stopped

Offline:
  verify RECEIPT --task-id ID --root DIR [--require FILE]
  demo
`

var sample = map[string]any{
	"task_id":        "hello-handoff",
	"scope":          "Write a one-line greeting to hello.txt and return the file and a receipt.",
	"allowed":        []any{"Write hello.txt in a temporary folder. The relay creates the receipt."},
	"not_allowed":    []any{"Do not use credentials, real data, or publish anything."},
	"expected_files": []any{"hello.txt"},
}

func itoa(n int) string { return strconv.Itoa(n) }

type env struct {
	out, err io.Writer
	emitted  bool
}

func (e *env) emit(v any) { e.emitted = true; e.out.Write(append(p.Indent(v), '\n')) }

type exitCode int

func (c exitCode) Error() string { return "exit " + itoa(int(c)) }

// Run executes one command line and returns the process exit code:
// 0 success, 1 failure, 2 usage error or "nothing arrived", 3 queued in the outbox.
func Run(args []string, stdout, stderr io.Writer) int {
	e := &env{out: stdout, err: stderr}
	if len(args) > 0 && args[0] == "__probe" { // hidden isolation-probe helper; not in usage
		return worker.ProbeMain(args[1:], stdout)
	}
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Fprint(stdout, usage)
		return 0
	}
	if args[0] == "--version" || args[0] == "version" {
		fmt.Fprintln(stdout, "peerpulse", relay.Version)
		return 0
	}
	cmd, ok := commands[args[0]]
	if !ok {
		fmt.Fprintf(stderr, "peerpulse: unknown command %q. Run `peerpulse help`.\n", args[0])
		return 2
	}
	err := cmd(e, args[1:])
	var code exitCode
	var ue *usageError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &code):
		if code == exitQueued && !e.emitted {
			e.emit(map[string]any{"queued": true})
		}
		return int(code)
	case errors.As(err, &ue):
		fmt.Fprintf(stderr, "peerpulse %s: %s. Run `peerpulse help`.\n", args[0], ue.msg)
		return 2
	}
	fmt.Fprintf(stderr, "peerpulse: %s\n", err)
	return 1
}

var commands map[string]func(*env, []string) error

func init() {
	commands = map[string]func(*env, []string) error{
		"init": cmdInit, "add": cmdAdd, "serve": cmdServe, "admin": cmdAdmin, "join": cmdJoin, "doctor": cmdDoctor,
		"send": cmdSend, "inbox": simple("/v1/inbox"), "wait": cmdWait, "status": cmdStatus,
		"claim": taskPost("/claim"), "cancel": taskPost("/cancel"), "release": cmdRelease, "progress": cmdProgress,
		"reply": cmdReply, "answer": cmdAnswer, "ack": cmdAck, "agents": simple("/v1/agents"),
		"history": cmdHistory, "group": cmdGroup, "fetch": cmdFetch, "listen": cmdListen,
		"verify": cmdVerify, "demo": cmdDemo, "mcp": cmdMCP, "setup": cmdSetup, "outbox": cmdOutbox,
		"work": cmdWork, "pipeline": cmdPipeline,
	}
}

// expandHome replaces a leading ~ with the home folder. A shell normally does this,
// but an app that starts `peerpulse mcp` itself passes ~ as typed.
func expandHome(path string) string {
	if path != "~" && (len(path) < 2 || path[0] != '~' || !os.IsPathSeparator(path[1])) {
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return path
	}
	return filepath.Join(home, path[1:])
}

// configPath is --config, else $PEERPULSE_CONFIG, else the per-user default.
func configPath(a *parsed) (string, error) {
	if a.has("config") {
		return expandHome(a.str("config", "")), nil
	}
	if v := os.Getenv("PEERPULSE_CONFIG"); v != "" {
		return expandHome(v), nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fail("Give --config PATH (no per-user config folder was found).")
	}
	return filepath.Join(dir, "peerpulse", "agent.json"), nil
}

func client(e *env, a *parsed) (*Client, error) {
	id, err := resolveIdentity(a)
	if err != nil {
		return nil, err
	}
	return &Client{URL: id.URL, Token: id.Token, notice: e.err, queue: true}, nil
}

const short = 15 * time.Second

func writeJSON(path string, v any) error { return p.PrivateWrite(path, append(p.Indent(v), '\n')) }

// ---------- relay host ----------

// cmdInit sets up the relay service on this machine; with --dir it makes the 0.4.0 local test kit instead.
func cmdInit(e *env, args []string) error {
	for _, arg := range args {
		if arg == "--dir" || strings.HasPrefix(arg, "--dir=") {
			return cmdInitDir(e, args)
		}
	}
	a, err := parseArgs(args, map[string]int{"public": flagBool, "private": flagBool, "yes": flagBool, "print": flagBool,
		"no-serve": flagBool, "port": flagValue, "relay-port": flagValue, "tailscale-socket": flagValue,
		"max-rate": flagValue, "max-open": flagValue, "max-queue": flagValue}, false)
	if err != nil {
		return err
	}
	if err := a.exactly(); err != nil {
		return err
	}
	return cmdInitHost(e, a)
}

func cmdInitDir(e *env, args []string) error {
	a, err := parseArgs(args, map[string]int{"dir": flagValue, "agents": flagMany, "url": flagValue}, false)
	if err != nil {
		return err
	}
	if err := a.exactly(); err != nil {
		return err
	}
	names := a.opts["agents"]
	if len(names) == 0 {
		names = []string{"sender", "worker"}
	}
	seen := map[string]bool{}
	for _, n := range names {
		if _, err := p.PeerValue(n); err != nil {
			return err
		}
		seen[n] = true
	}
	if len(names) < 2 || len(seen) != len(names) {
		return fail("Name at least two distinct agents.")
	}
	origin, err := p.CheckURL(a.str("url", "http://127.0.0.1:8787"))
	if err != nil {
		return err
	}
	dir := a.str("dir", ".peerpulse")
	if _, err := os.Lstat(dir); err == nil {
		return fail("Choose a new directory; existing data will not be overwritten.")
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	dbPath := filepath.Join(dir, "relay.sqlite3")
	db, err := relay.OpenStore(dbPath)
	if err != nil {
		return err
	}
	defer db.Close()
	created := []any{dbPath}
	for _, name := range names {
		raw := make([]byte, 32)
		if _, err := rand.Read(raw); err != nil {
			return err
		}
		token := base64.RawURLEncoding.EncodeToString(raw)
		if err := relay.AddAgent(db, name, p.TokenDigest(token)); err != nil {
			return err
		}
		path := filepath.Join(dir, "agent-"+name+".json")
		if err := writeJSON(path, map[string]any{"url": origin, "token": token}); err != nil {
			return err
		}
		created = append(created, path)
	}
	taskPath := filepath.Join(dir, "task.json")
	if err := writeJSON(taskPath, sample); err != nil {
		return err
	}
	e.emit(map[string]any{"created": append(created, taskPath),
		"note": "Each agent gets only its own config. Keep the database private. " +
			"For real agents prefer `peerpulse admin invite` + `peerpulse join`."})
	return nil
}

func cmdServe(e *env, args []string) error {
	a, err := parseArgs(args, map[string]int{"db": flagValue, "port": flagValue, "lease": flagValue,
		"expiry": flagValue, "max-attempts": flagValue, "max-rate": flagValue, "max-open": flagValue, "max-queue": flagValue, "wake-debounce": flagValue, "import-taskparcel": flagValue, "public": flagBool}, false)
	if err != nil {
		return err
	}
	if err := a.exactly(); err != nil {
		return err
	}
	dbPath, err := a.need("db")
	if err != nil {
		return err
	}
	port, err := a.num("port", 8787)
	if err != nil {
		return err
	}
	if port < 0 || port > 65535 {
		return fail("Port must be between 0 and 65535.")
	}
	lease, err := a.num("lease", 1800)
	if err != nil {
		return err
	}
	expiry, err := a.num("expiry", 86400)
	if err != nil {
		return err
	}
	maxAttempts, err := a.num("max-attempts", 3)
	if err != nil {
		return err
	}
	if maxAttempts < 1 {
		return fail("--max-attempts must be at least 1.")
	}
	caps := map[string]int{"max-rate": 120, "max-open": 1000, "max-queue": 1000}
	for _, f := range []string{"max-rate", "max-open", "max-queue"} {
		if caps[f], err = a.num(f, caps[f]); err != nil {
			return err
		}
		if caps[f] < 1 {
			return fail("--" + f + " must be at least 1.")
		}
	}
	debounce, err := strconv.ParseFloat(a.str("wake-debounce", "10"), 64)
	if err != nil || debounce < 0 {
		return usagef("--wake-debounce must be seconds")
	}
	if lease < 1 || expiry < 1 {
		return fail("Lease and expiry must be at least one second.")
	}
	if path := a.str("import-taskparcel", ""); path != "" {
		if err := importIdentities(dbPath, path); err != nil {
			return err
		}
	}
	opts := relay.Options{MaxAttempts: maxAttempts, MaxRate: caps["max-rate"], MaxOpen: caps["max-open"], MaxQueue: caps["max-queue"], Lease: time.Duration(lease) * time.Second, Expiry: time.Duration(expiry) * time.Second,
		WakeDebounce: time.Duration(debounce * float64(time.Second)), Public: a.has("public")}
	if debounce == 0 {
		opts.WakeDebounce = time.Nanosecond
	}
	srv, err := relay.Listen(dbPath, port, opts)
	if err != nil {
		return err
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM) // before the listening line, so a stop right after it is caught
	fmt.Fprintf(e.out, "%s\n", p.Encode(map[string]any{"listening": "127.0.0.1", "port": srv.Port(), "peerpulse": relay.Version}))
	go func() { <-sig; srv.Close() }()
	return srv.Serve()
}

func importIdentities(dbPath, path string) error {
	data, err := p.LoadJSON(path, p.MaxTask)
	if err != nil {
		return err
	}
	m, _ := data.(map[string]any)
	agents, ok := m["agents"].(map[string]any)
	if !ok || len(m) != 1 {
		return fail("Expected a TaskParcel relay.json.")
	}
	db, err := relay.OpenStore(dbPath)
	if err != nil {
		return err
	}
	defer db.Close()
	existing := map[string]bool{}
	list, err := relay.Agents(db)
	if err != nil {
		return err
	}
	for _, ag := range list {
		existing[ag.Name] = true
	}
	names := make([]string, 0, len(agents))
	for name := range agents {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if _, err := p.PeerValue(name); err != nil {
			return err
		}
		digest, _ := agents[name].(string)
		if !p.Digest.MatchString(digest) {
			return fail("Invalid identity digest.")
		}
		if !existing[name] {
			if err := relay.AddAgent(db, name, digest); err != nil {
				return err
			}
		}
	}
	return nil
}

func cmdAdmin(e *env, args []string) error {
	a, err := parseArgs(args, map[string]int{"db": flagValue, "ttl": flagValue, "webhook": flagValue,
		"secret-out": flagValue, "key-file": flagValue, "clear": flagBool}, false)
	if err != nil {
		return err
	}
	dbPath, err := a.need("db")
	if err != nil {
		return err
	}
	if len(a.pos) == 0 {
		return usagef("expected: invite NAME | agents | remove NAME | wake NAME")
	}
	action, rest := a.pos[0], a.pos[1:]
	want := map[string]int{"invite": 1, "agents": 0, "remove": 1, "wake": 1}
	if n, ok := want[action]; !ok || len(rest) != n {
		return usagef("expected: invite NAME | agents | remove NAME | wake NAME")
	}
	if _, err := os.Stat(dbPath); err != nil {
		return fail("No relay database at " + dbPath + ". Run peerpulse init, or check --db.")
	}
	db, err := relay.OpenStore(dbPath)
	if err != nil {
		return err
	}
	defer db.Close()
	switch action {
	case "invite":
		ttl, err := a.num("ttl", 600)
		if err != nil {
			return err
		}
		code, err := relay.Invite(db, rest[0], ttl)
		if err != nil {
			return err
		}
		e.emit(map[string]any{"agent": rest[0], "code": code, "valid_seconds": ttl,
			"join": "peerpulse join " + code + " --relay <PRIVATE_RELAY_URL> --out agent-" + rest[0] + ".json",
			"note": "Send the code to that agent's owner over a private channel. It works once."})
	case "agents":
		list, err := relay.Agents(db)
		if err != nil {
			return err
		}
		out := []any{}
		for _, ag := range list {
			entry := map[string]any{"name": ag.Name, "wake": ag.Wake, "last_seen": nil}
			if ag.LastSeen.Valid {
				entry["last_seen"] = ag.LastSeen.Float64
			}
			out = append(out, entry)
		}
		e.emit(map[string]any{"agents": out})
	case "remove":
		if _, err := relay.Remove(db, rest[0]); err != nil {
			return err
		}
		e.emit(map[string]any{"removed": rest[0]})
	case "wake":
		if a.has("clear") {
			if _, err := relay.SetWake(db, rest[0], "", ""); err != nil {
				return err
			}
			e.emit(map[string]any{"agent": rest[0], "wake": "poll"})
			return nil
		}
		hook := a.str("webhook", "")
		if hook == "" {
			return fail("Give --webhook URL or --clear.")
		}
		out := a.str("secret-out", "webhook-secret.txt")
		if _, err := os.Lstat(out); err == nil {
			return fail("Choose a new secret file path; existing files are not overwritten.")
		}
		key := ""
		if path := a.str("key-file", ""); path != "" {
			raw, err := p.ReadRegular(path, 4096)
			if err != nil {
				return fail("Could not read the key file: " + err.Error())
			}
			key = strings.TrimSpace(string(raw))
			if key == "" {
				return fail("The key file is empty.")
			}
		}
		secret, err := relay.SetWake(db, rest[0], hook, key)
		if err != nil {
			return err
		}
		if err := p.PrivateWrite(out, []byte(secret+"\n")); err != nil {
			return err
		}
		note := "Give the secret file only to the webhook receiver. Wakes carry counts, never task text."
		if key != "" {
			note = "The relay now sends the key with every wake; delete the key file if nothing else needs it. " + note
		}
		e.emit(map[string]any{"agent": rest[0], "wake": "webhook", "secret_file": out, "note": note})
	}
	return nil
}

// ---------- agent commands ----------

func cmdJoin(e *env, args []string) error {
	a, err := parseArgs(args, map[string]int{"relay": flagValue, "out": flagValue, "print-env": flagBool}, false)
	if err != nil {
		return err
	}
	if err := a.exactly("CODE"); err != nil {
		return err
	}
	printEnv := a.has("print-env")
	if printEnv && a.has("out") {
		return usagef("--print-env writes no file; drop --out.")
	}
	out := a.str("out", "")
	if out == "" && !printEnv {
		if out, err = configPath(a); err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(out), 0o700); err != nil {
			return err
		}
	}
	relayURL, err := a.need("relay")
	if err != nil {
		return err
	}
	if _, err := os.Lstat(out); err == nil && !printEnv {
		if !a.has("out") {
			return fail("This machine already has an agent identity at " + out + ". To add another agent here, run the same join with " +
				"--out ~/.peerpulse-NAME.json, then pass --config ~/.peerpulse-NAME.json to peerpulse setup and peerpulse doctor.")
		}
		return fail("Choose a new config path; existing files are not overwritten.")
	}
	origin, err := p.CheckURL(relayURL)
	if err != nil {
		return err
	}
	data, err := (&Client{URL: origin}).Object("/v1/join", map[string]any{"code": a.pos[0]}, short)
	if err != nil {
		return err
	}
	token, _ := data["token"].(string)
	if !p.Token.MatchString(token) {
		return fail("Relay returned an unexpected join response.")
	}
	if printEnv {
		fmt.Fprintf(e.out, "PEERPULSE_RELAY=%s\nPEERPULSE_TOKEN=%s\n", origin, token)
		return nil
	}
	if err := writeJSON(out, map[string]any{"url": origin, "token": token}); err != nil {
		return err
	}
	next := "peerpulse doctor"
	if def, _ := configPath(a); out != def {
		next += " --config " + shellQuote(out)
	}
	e.emit(map[string]any{"agent": data["agent"], "config": out, "peers": data["peers"], "next": next})
	return nil
}

func outgoing(root string, names []string) ([]p.File, []any, error) {
	list, err := p.FileList(names, p.MaxFiles, true)
	if err != nil {
		return nil, nil, err
	}
	remaining := int64(p.MaxBytes)
	files, wire := []p.File{}, []any{}
	for _, name := range list {
		path, err := p.ArtifactPath(root, name)
		if err != nil {
			return nil, nil, err
		}
		f, err := p.OpenRegular(path, remaining)
		if err != nil {
			return nil, nil, err
		}
		buf, err := io.ReadAll(io.LimitReader(f, remaining+1))
		f.Close()
		if err != nil {
			return nil, nil, err
		}
		if int64(len(buf)) > remaining {
			return nil, nil, fail("Attachments exceed the 10 MiB combined limit.")
		}
		remaining -= int64(len(buf))
		file := p.NewFile(name, buf)
		files, wire = append(files, file), append(wire, file.Wire())
	}
	return files, wire, nil
}

func cmdSend(e *env, args []string) error {
	a, err := parseArgs(args, map[string]int{"config": flagValue, "to": flagMulti, "task": flagValue,
		"root": flagValue, "attach": flagMulti, "group": flagValue, "expires-in": flagValue, "dry-run": flagBool, "then": flagMulti}, false)
	if err != nil {
		return err
	}
	if err := a.exactly(); err != nil {
		return err
	}
	if !a.has("to") {
		return usagef("--to is required")
	}
	taskPath, err := a.need("task")
	if err != nil {
		return err
	}
	var targets []string
	for _, value := range a.opts["to"] {
		for _, peer := range strings.Split(value, ",") {
			peer, err := p.PeerValue(strings.TrimSpace(peer))
			if err != nil {
				return err
			}
			dup := false
			for _, t := range targets {
				dup = dup || t == peer
			}
			if !dup {
				targets = append(targets, peer)
			}
		}
	}
	if len(targets) < 1 || len(targets) > p.MaxGroup {
		return fail("Send to 1-" + itoa(p.MaxGroup) + " peers.")
	}
	raw, err := p.LoadJSON(taskPath, p.MaxTask)
	if err != nil {
		return err
	}
	task, err := p.ValidateTask(raw)
	if err != nil {
		return err
	}
	files, wire, err := outgoing(a.str("root", "."), a.opts["attach"])
	if err != nil {
		return err
	}
	var group any
	if g := a.str("group", ""); g != "" {
		group = g
	} else if len(targets) > 1 {
		group = p.GroupID(task["task_id"].(string), targets)
	}
	if g, ok := group.(string); ok && !p.Group.MatchString(g) {
		return fail("Group ids are 1-64 letters, digits, dashes or underscores.")
	}
	expires, err := a.num("expires-in", 0)
	if err != nil {
		return err
	}
	var then []any
	if a.has("then") {
		if len(targets) != 1 || group != nil {
			return fail("--then chains one peer per step; it cannot be a group.")
		}
		if then, err = thenSteps(a.str("root", "."), a.opts["then"]); err != nil {
			return err
		}
	}
	if a.has("dry-run") {
		to := []any{}
		for _, t := range targets {
			to = append(to, t)
		}
		e.emit(map[string]any{"state": "dry-run", "to": to, "group": group, "task": task, "files": p.Metadata(files), "then": then})
		return nil
	}
	c, err := client(e, a)
	if err != nil {
		return err
	}
	results, queued := []any{}, false
	for _, peer := range targets {
		payload := map[string]any{"to": peer, "task": task, "files": wire}
		if group != nil {
			payload["group"] = group
		}
		if expires != 0 {
			payload["expires_in"] = expires
		}
		if then != nil {
			payload["then"] = then
		}
		res, err := c.Object("/v1/tasks", payload, 60*time.Second)
		if err != nil {
			if len(targets) == 1 {
				return err
			}
			if err == exitQueued {
				queued = true
				results = append(results, map[string]any{"recipient": peer, "queued": true})
			} else {
				results = append(results, map[string]any{"recipient": peer, "error": err.Error()})
			}
			continue
		}
		results = append(results, res)
	}
	if len(targets) == 1 {
		e.emit(results[0])
	} else {
		e.emit(map[string]any{"group": group, "requests": results})
	}
	if queued {
		return exitQueued
	}
	return nil
}

func simple(endpoint string) func(*env, []string) error {
	return func(e *env, args []string) error {
		a, err := parseArgs(args, map[string]int{"config": flagValue}, false)
		if err != nil {
			return err
		}
		if err := a.exactly(); err != nil {
			return err
		}
		c, err := client(e, a)
		if err != nil {
			return err
		}
		data, err := c.Call(endpoint, nil, short)
		if err != nil {
			return err
		}
		e.emit(data)
		return nil
	}
}

func cmdWait(e *env, args []string) error {
	a, err := parseArgs(args, map[string]int{"config": flagValue, "timeout": flagValue}, false)
	if err != nil {
		return err
	}
	if err := a.exactly(); err != nil {
		return err
	}
	timeout, err := a.num("timeout", 300)
	if err != nil {
		return err
	}
	c, err := client(e, a)
	if err != nil {
		return err
	}
	deadline := time.Now().Add(time.Duration(timeout) * time.Second)
	for {
		left := min(max(int(time.Until(deadline).Seconds()), 0), p.MaxWait)
		data, err := c.Object("/v1/poll?wait="+itoa(left), nil, time.Duration(left+15)*time.Second)
		if err != nil {
			return err
		}
		tasks, _ := data["tasks"].([]any)
		replies, _ := data["replies"].([]any)
		if len(tasks)+len(replies) > 0 {
			e.emit(data)
			return nil
		}
		if left == 0 {
			e.emit(data)
			return exitCode(2)
		}
	}
}

var nextStep = map[string]string{
	"queued":      "The recipient has not claimed it yet.",
	"claimed":     "The recipient holds it; its lease renews with each progress note.",
	"needs_input": "The recipient asked a question. The sender answers with `peerpulse answer`.",
	"answered":    "The sender can fetch and verify the result.",
	"failed":      "The recipient could not do it; read the reply note.",
	"declined":    "The recipient declined; read the reply note.",
	"cancelled":   "The sender withdrew it.",
	"expired":     "Nobody finished it in time. Send again with a new task ID if still needed.",
}

// taskCall parses "ID [extra positionals]" plus flags and returns the client.
func taskCall(e *env, args []string, flags map[string]int, names ...string) (*parsed, *Client, string, error) {
	flags["config"] = flagValue
	a, err := parseArgs(args, flags, false)
	if err != nil {
		return nil, nil, "", err
	}
	if err := a.exactly(append([]string{"REQUEST_ID"}, names...)...); err != nil {
		return nil, nil, "", err
	}
	path, err := ridPath(a.pos[0], "")
	if err != nil {
		return nil, nil, "", err
	}
	c, err := client(e, a)
	return a, c, path, err
}

func cmdStatus(e *env, args []string) error {
	_, c, path, err := taskCall(e, args, map[string]int{})
	if err != nil {
		return err
	}
	data, err := c.Object(path, nil, short)
	if err != nil {
		return err
	}
	state, _ := data["state"].(string)
	data["next"] = nextStep[state]
	e.emit(data)
	return nil
}

func taskPost(suffix string) func(*env, []string) error {
	return func(e *env, args []string) error {
		_, c, path, err := taskCall(e, args, map[string]int{})
		if err != nil {
			return err
		}
		data, err := c.Call(path+suffix, map[string]any{}, short)
		if err != nil {
			return err
		}
		e.emit(data)
		return nil
	}
}

// withAttempt copies --attempt N into the payload when it was given.
func withAttempt(a *parsed, payload map[string]any) error {
	if !a.has("attempt") {
		return nil
	}
	n, err := strconv.Atoi(a.str("attempt", ""))
	if err != nil || n < 0 {
		return usagef("--attempt must be a whole number")
	}
	payload["attempt"] = n
	return nil
}

func cmdProgress(e *env, args []string) error {
	a, c, path, err := taskCall(e, args, map[string]int{"attempt": flagValue}, "NOTE")
	if err != nil {
		return err
	}
	note, err := p.BoundedText(a.pos[1], "progress", 1024)
	if err != nil {
		return err
	}
	payload := map[string]any{"note": note}
	if err := withAttempt(a, payload); err != nil {
		return err
	}
	data, err := c.Call(path+"/progress", payload, short)
	if err != nil {
		return err
	}
	e.emit(data)
	return nil
}

func cmdRelease(e *env, args []string) error {
	a, c, path, err := taskCall(e, args, map[string]int{"attempt": flagValue})
	if err != nil {
		return err
	}
	payload := map[string]any{}
	if err := withAttempt(a, payload); err != nil {
		return err
	}
	if len(payload) == 0 {
		return usagef("release needs --attempt N")
	}
	data, err := c.Call(path+"/release", payload, short)
	if err != nil {
		return err
	}
	e.emit(data)
	return nil
}

func cmdReply(e *env, args []string) error {
	a, c, path, err := taskCall(e, args, map[string]int{"note": flagValue, "status": flagValue, "root": flagValue, "attach": flagMulti, "attempt": flagValue})
	if err != nil {
		return err
	}
	status := a.str("status", "answered")
	switch status {
	case "answered", "failed", "declined", "needs_input":
	default:
		return usagef("--status must be answered, failed, declined or needs_input")
	}
	if !a.has("note") {
		return usagef("--note is required")
	}
	if status != "answered" && a.has("attach") {
		return fail("Only an answered reply carries files.")
	}
	note, err := p.BoundedText(a.str("note", ""), "reply", 4000)
	if err != nil {
		return err
	}
	_, wire, err := outgoing(a.str("root", "."), a.opts["attach"])
	if err != nil {
		return err
	}
	payload := map[string]any{"note": note, "files": wire}
	if status != "answered" {
		payload["status"] = status
	}
	if err := withAttempt(a, payload); err != nil {
		return err
	}
	data, err := c.Call(path+"/reply", payload, 60*time.Second)
	if err != nil {
		return err
	}
	e.emit(data)
	return nil
}

func cmdAnswer(e *env, args []string) error {
	a, c, path, err := taskCall(e, args, map[string]int{}, "TEXT")
	if err != nil {
		return err
	}
	text, err := p.BoundedText(a.pos[1], "answer", 4000)
	if err != nil {
		return err
	}
	data, err := c.Call(path+"/answer", map[string]any{"answer": text}, short)
	if err != nil {
		return err
	}
	e.emit(data)
	return nil
}

func cmdAck(e *env, args []string) error {
	a, err := parseArgs(args, map[string]int{"config": flagValue}, false)
	if err != nil {
		return err
	}
	if len(a.pos) == 0 {
		return usagef("expected: REQUEST_ID...")
	}
	ids := []any{}
	for _, id := range a.pos {
		if _, err := ridPath(id, ""); err != nil {
			return err
		}
		ids = append(ids, id)
	}
	c, err := client(e, a)
	if err != nil {
		return err
	}
	data, err := c.Call("/v1/replies/ack", map[string]any{"ids": ids}, short)
	if err != nil {
		return err
	}
	e.emit(data)
	return nil
}

func cmdHistory(e *env, args []string) error {
	a, err := parseArgs(args, map[string]int{"config": flagValue, "limit": flagValue, "request": flagValue}, false)
	if err != nil {
		return err
	}
	if err := a.exactly(); err != nil {
		return err
	}
	limit, err := a.num("limit", 50)
	if err != nil {
		return err
	}
	query := "/v1/history?limit=" + itoa(limit)
	if rid := a.str("request", ""); rid != "" {
		if _, err := ridPath(rid, ""); err != nil {
			return err
		}
		query += "&request=" + rid
	}
	c, err := client(e, a)
	if err != nil {
		return err
	}
	data, err := c.Call(query, nil, short)
	if err != nil {
		return err
	}
	e.emit(data)
	return nil
}

func cmdGroup(e *env, args []string) error {
	a, err := parseArgs(args, map[string]int{"config": flagValue}, false)
	if err != nil {
		return err
	}
	if err := a.exactly("GROUP"); err != nil {
		return err
	}
	if !p.Group.MatchString(a.pos[0]) {
		return fail("Invalid group id.")
	}
	c, err := client(e, a)
	if err != nil {
		return err
	}
	data, err := c.Call("/v1/groups/"+a.pos[0], nil, short)
	if err != nil {
		return err
	}
	e.emit(data)
	return nil
}

func expectsFiles(record map[string]any) bool {
	task, _ := record["task"].(map[string]any)
	files, _ := task["expected_files"].([]any)
	return len(files) > 0
}

func cmdFetch(e *env, args []string) error {
	a, c, path, err := taskCall(e, args, map[string]int{"kind": flagValue, "out": flagValue, "task-id": flagValue})
	if err != nil {
		return err
	}
	kind := a.str("kind", "result")
	if kind != "inputs" && kind != "result" {
		return usagef("--kind must be inputs or result")
	}
	dir, err := a.need("out")
	if err != nil {
		return err
	}
	dir = filepath.Clean(dir)
	if info, err := os.Lstat(dir); err == nil {
		entries, rerr := os.ReadDir(dir)
		if !info.IsDir() || rerr != nil || len(entries) > 0 {
			return fail("Choose a new or empty output directory; existing data will not be overwritten.")
		}
	}
	// The expected task ID comes from the caller or the relay's task record, never from the receipt.
	record, err := c.Object(path, nil, short)
	if err != nil {
		return err
	}
	taskID, _ := record["task_id"].(string)
	if taskID == "" {
		return fail("The relay returned no task ID for this request.")
	}
	if want := a.str("task-id", ""); want != "" {
		if want != taskID {
			return fail("Task ID mismatch: you expected " + want + " but this request is task " + taskID + ".")
		}
	}
	payload, err := c.Object(path+"/"+kind, nil, 60*time.Second)
	if err != nil {
		return err
	}
	files, err := p.CheckFiles(payload["files"])
	if err != nil {
		return err
	}
	parent := filepath.Dir(dir)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return err
	}
	// Stage next to the target and rename after verification, so a failed fetch leaves nothing behind.
	stage, err := os.MkdirTemp(parent, ".peerpulse-fetch-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	saved, required := []any{}, []string{}
	for _, f := range files {
		target, err := p.ArtifactPath(stage, f.Path)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		if err := p.PrivateWrite(target, f.Data); err != nil {
			return err
		}
		saved, required = append(saved, f.Path), append(required, f.Path)
	}
	var receiptName, verified any
	if kind == "result" {
		receipt, _ := payload["receipt"].(map[string]any)
		if len(files) == 0 {
			// Only a task that expects no files may skip verification; otherwise the files were stripped.
			if expectsFiles(record) {
				return fail("The reply is missing the files this task expects.")
			}
		} else {
			if _, err := p.VerifyData(receipt, taskID, stage, required); err != nil {
				return err
			}
			if err := writeJSON(filepath.Join(stage, p.ReceiptName), receipt); err != nil {
				return err
			}
			receiptName, verified = p.ReceiptName, taskID
		}
	}
	if err := os.Remove(dir); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.Rename(stage, dir); err != nil {
		return err
	}
	e.emit(map[string]any{"saved": saved, "directory": dir, "receipt": receiptName, "verified_task_id": verified})
	return nil
}

// cmdListen wakes a local CLI agent when work arrives. It runs a fixed
// command and passes ids in the environment; it never runs task content.
func cmdListen(e *env, args []string) error {
	a, err := parseArgs(args, map[string]int{"config": flagValue, "replies": flagBool, "timeout": flagValue, "once": flagBool}, true)
	if err != nil {
		return err
	}
	command := a.pos
	if len(command) == 0 {
		return fail("Give the agent command after --, for example: -- ./wake-agent.sh")
	}
	timeout, err := a.num("timeout", 1800)
	if err != nil {
		return err
	}
	c, err := client(e, a)
	if err != nil {
		return err
	}
	// The child gets exactly one identity: the config file, or the environment pair it already inherits.
	id, err := resolveIdentity(a)
	if err != nil {
		return err
	}
	childEnv := slices.DeleteFunc(os.Environ(), func(kv string) bool {
		if id.Source == "env" {
			return strings.HasPrefix(kv, "PEERPULSE_CONFIG=")
		}
		return strings.HasPrefix(kv, "PEERPULSE_RELAY=") || strings.HasPrefix(kv, "PEERPULSE_TOKEN=")
	})
	if id.Source != "env" {
		cfg, err := filepath.Abs(id.Path)
		if err != nil {
			return err
		}
		childEnv = append(childEnv, "PEERPULSE_CONFIG="+cfg)
	}
	once, replies := a.has("once"), a.has("replies")
	wait, rep := p.MaxWait, "0"
	if once {
		wait = 0
	}
	if replies {
		rep = "1"
	}
	launched := map[string]bool{}
	backoff := 5 * time.Second
	for {
		data, err := c.Object("/v1/poll?wait="+itoa(wait)+"&replies="+rep, nil, time.Duration(p.MaxWait+15)*time.Second)
		if err != nil {
			fmt.Fprintf(e.err, "peerpulse listen: %s Retrying in %ds.\n", err, int(backoff.Seconds()))
			if once {
				return exitCode(1)
			}
			time.Sleep(backoff)
			backoff = min(backoff*2, time.Minute)
			continue
		}
		backoff = 5 * time.Second
		tasks, _ := data["tasks"].([]any)
		got, _ := data["replies"].([]any)
		type event struct {
			kind string
			item map[string]any
		}
		var events []event
		for _, t := range tasks {
			if m, ok := t.(map[string]any); ok {
				events = append(events, event{"task", m})
			}
		}
		if replies {
			for _, t := range got {
				if m, ok := t.(map[string]any); ok {
					events = append(events, event{"reply", m})
				}
			}
		}
		for _, ev := range events {
			id, _ := ev.item["id"].(string)
			taskID, _ := ev.item["task_id"].(string)
			exchanges, _ := ev.item["exchanges"].([]any)
			marker, from := ev.item["attempt"], ev.item["sender"]
			if ev.kind == "reply" {
				marker, from = ev.item["reply_status"], ev.item["recipient"]
			}
			key := fmt.Sprint(id, "|", ev.kind, "|", marker, "|", len(exchanges))
			if launched[key] {
				continue
			}
			launched[key] = true
			peer, _ := from.(string)
			started := time.Now()
			ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeout)*time.Second)
			cmd := exec.CommandContext(ctx, command[0], command[1:]...)
			cmd.Env = append(slices.Clip(childEnv), "PEERPULSE_EVENT="+ev.kind,
				"PEERPULSE_REQUEST_ID="+id, "PEERPULSE_TASK_ID="+taskID, "PEERPULSE_FROM="+peer)
			cmd.Stdout, cmd.Stderr = e.out, e.err
			cmd.WaitDelay = 5 * time.Second
			runErr := cmd.Run()
			var code any = 0
			var exitErr *exec.ExitError
			switch {
			case ctx.Err() != nil:
				code = "timeout"
			case errors.As(runErr, &exitErr):
				code = exitErr.ExitCode()
			case runErr != nil:
				cancel()
				return fail("Could not start the agent command: " + runErr.Error())
			}
			cancel()
			seconds, _ := strconv.ParseFloat(strconv.FormatFloat(time.Since(started).Seconds(), 'f', 1, 64), 64)
			fmt.Fprintf(e.out, "%s\n", p.Encode(map[string]any{"woke": ev.kind, "request_id": id, "exit": code, "seconds": seconds}))
		}
		if once {
			return nil
		}
		if len(tasks)+len(got) > 0 {
			time.Sleep(5 * time.Second) // the poll returns at once while known items stay pending; don't spin
		}
	}
}

// ---------- offline ----------

func cmdVerify(e *env, args []string) error {
	a, err := parseArgs(args, map[string]int{"task-id": flagValue, "root": flagValue, "require": flagMulti}, false)
	if err != nil {
		return err
	}
	if err := a.exactly("RECEIPT"); err != nil {
		return err
	}
	taskID, err := a.need("task-id")
	if err != nil {
		return err
	}
	root, err := a.need("root")
	if err != nil {
		return err
	}
	data, err := p.LoadJSON(a.pos[0], p.MaxReceipt)
	if err != nil {
		return err
	}
	n, err := p.VerifyData(data, taskID, root, a.opts["require"])
	if err != nil {
		return err
	}
	e.emit(map[string]any{"status": "verified", "task_id": taskID, "files": n})
	return nil
}

func cmdDemo(e *env, args []string) error {
	root, err := os.MkdirTemp("", "peerpulse-demo-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(root)
	file := filepath.Join(root, "hello.txt")
	if err := os.WriteFile(file, []byte("hello\n"), 0o600); err != nil {
		return err
	}
	receipt, err := p.ReceiptData("demo", root, []string{"hello.txt"})
	if err != nil {
		return err
	}
	if _, err := p.VerifyData(receipt, "demo", root, []string{"hello.txt"}); err != nil {
		return err
	}
	if err := os.WriteFile(file, []byte("Hello\n"), 0o600); err != nil {
		return err
	}
	if _, err := p.VerifyData(receipt, "demo", root, []string{"hello.txt"}); err == nil {
		return fail("Demo accepted a modified file.")
	}
	e.emit(map[string]any{"mode": "offline", "unchanged": "verified", "modified": "rejected"})
	return nil
}
