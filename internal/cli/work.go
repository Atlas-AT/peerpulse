//go:build !windows

package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	p "github.com/atlas-at/peerpulse/internal/protocol"
	"github.com/atlas-at/peerpulse/internal/worker"
)

const workUsage = `peerpulse work: run this machine's Claude Code as restricted PeerPulse workers (Claude Code's own --restricted mode, no OS sandbox; Codex workers are disabled).

  work --join CODE --relay URL --from a,b [--repo LABEL=PATH]... [--allow-shell AGENT]... [--model AGENT=M]...
                       redeem a machine code from peerpulse add --machine; each worker takes tasks
                       only from the senders in --from (timeout 20m)
  work --check [AGENT] [--yes]
                       probe each worker's vendor CLI and record the result. Claude's check spends one
                       model call (two with --allow-shell); --yes agrees to that without asking
  work --list          per worker: vendor, version, check status, exact argv, env names, last probes
  work --set AGENT --from a,b | --timeout 30m | --allow-shell=false
                       change one worker (timeout at most 60m)
  work --install       run peerpulse work as a user service (launchd or systemd --user)
  work [--wait]        serve every checked worker until stopped; unchecked ones are skipped
                       (--wait: wait for another running peerpulse work to stop instead of exiting)
`

// codexDisabled is why a Codex worker does not run: its check fails closed on this account.
const codexDisabled = "Codex workers stay off: their check cannot pass until the owner's live check clears the model gate and the rc-marker probe."

// The worker machine as work sees it; tests replace these.
var (
	workAdapters = func(dir string) map[string]worker.Adapter {
		return map[string]worker.Adapter{"claude": &worker.Claude{Dir: dir}, "codex": &worker.Codex{Dir: dir}}
	}
	workContext = func() (context.Context, context.CancelFunc) {
		// SIGHUP too, so a closed terminal cancels a check and its run is cleaned up; but not when it
		// is ignored (nohup): Notify would un-ignore it and a logout would stop serving.
		sigs := []os.Signal{os.Interrupt, syscall.SIGTERM}
		if !signal.Ignored(syscall.SIGHUP) {
			sigs = append(sigs, syscall.SIGHUP)
		}
		return signal.NotifyContext(context.Background(), sigs...)
	}
)

// workerDir holds workers/*.json and state/: os.UserConfigDir()/peerpulse.
func workerDir() (string, error) {
	d, err := os.UserConfigDir()
	if err != nil {
		return "", fail("No per-user config folder was found.")
	}
	return filepath.Join(d, "peerpulse"), nil
}

// workerRelay reaches the relay as cli.Client does (dialRelay: the tailnet DNS fallback), but
// straight, with no outbox, and keeping the relay's "state" field (worker.RelayError).
func workerRelay(w worker.WorkerConfig) worker.Relay {
	return worker.HTTPRelay{URL: w.URL, Token: w.Token, Dial: dialRelay}
}

// lockWork takes dir/state/work.lock for the process lifetime: Recover's sweep of run folders must
// never run beside a live Run, nor a check's run folder beside Recover. With wait it blocks until
// the other holder stops (the service, so it is not restarted in a loop); else it refuses.
func lockWork(dir string, wait bool, notice ...func()) (release func(), err error) {
	state := filepath.Join(dir, "state")
	if err := os.MkdirAll(state, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(state, "work.lock"), os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if !wait {
			f.Close()
			return nil, fail("another peerpulse work is running")
		}
		for _, n := range notice {
			n()
		}
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
			f.Close()
			return nil, err
		}
	}
	return func() { f.Close() }, nil
}

var workModes = map[string][]string{
	"join":    {"join", "relay", "from", "repo", "allow-shell", "model"},
	"check":   {"check", "yes"},
	"list":    {"list"},
	"set":     {"set", "from", "timeout", "allow-shell"},
	"install": {"install"},
	"":        {"wait"},
}

func cmdWork(e *env, args []string) error {
	if slices.Contains(args, "--help") || slices.Contains(args, "-h") {
		fmt.Fprint(e.out, workUsage)
		return nil
	}
	a, err := parseArgs(args, map[string]int{"join": flagValue, "relay": flagValue, "from": flagValue, "repo": flagMulti,
		"allow-shell": flagMulti, "model": flagMulti, "check": flagBool, "yes": flagBool, "list": flagBool, "set": flagValue,
		"timeout": flagValue, "install": flagBool, "wait": flagBool}, false)
	if err != nil {
		return err
	}
	mode := ""
	for m := range workModes {
		if m != "" && a.has(m) {
			if mode != "" {
				return usagef("use one of --join, --check, --list, --set and --install")
			}
			mode = m
		}
	}
	for name := range a.opts {
		if !slices.Contains(workModes[mode], name) {
			return usagef("--%s does not go with this work command", name)
		}
	}
	dir, err := workerDir()
	if err != nil {
		return err
	}
	switch mode {
	case "join":
		return workJoin(e, a, dir)
	case "check":
		return workCheck(e, a, dir)
	case "list":
		if err := a.exactly(); err != nil {
			return err
		}
		return workList(e, dir)
	case "set":
		return workSet(e, a, dir)
	case "install":
		if err := a.exactly(); err != nil {
			return err
		}
		return workInstall(e)
	}
	if err := a.exactly(); err != nil {
		return err
	}
	return workRun(e, dir, a.has("wait"))
}

// senders parses --from: a comma-separated list of agent names.
func senders(list string) ([]string, error) {
	var out []string
	for _, s := range strings.Split(list, ",") {
		if _, err := p.PeerValue(s); err != nil {
			return nil, usagef("--from takes agent names separated by commas: %q is not one", s)
		}
		out = append(out, s)
	}
	return out, nil
}

var (
	repoLabel = regexp.MustCompile(`^[a-z0-9-]+$`)
	modelName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:\[\]-]{0,127}$`)
	// claudeAlias is a Claude model alias (or the invite's MODEL placeholder): the init reports the
	// full ID it resolves to, so the init check could never match it.
	claudeAlias = regexp.MustCompile(`(?i)^(sonnet|opus|haiku|opusplan|default|best|model)(\[[^\]]*\])?$`)
)

const fullModelNote = "Claude workers need a full model ID such as claude-sonnet-5-5, not an alias: the init check compares the full ID."

// agentValues parses repeated AGENT=VALUE flags.
func agentValues(a *parsed, flag string, ok *regexp.Regexp) (map[string]string, error) {
	out := map[string]string{}
	for _, v := range a.opts[flag] {
		k, val, found := strings.Cut(v, "=")
		if !found || !ok.MatchString(val) {
			return nil, usagef("--%s takes NAME=VALUE, not %q", flag, v)
		}
		out[k] = val
	}
	return out, nil
}

func workJoin(e *env, a *parsed, dir string) error {
	if err := a.exactly(); err != nil {
		return err
	}
	relayURL, err := a.need("relay")
	if err != nil {
		return err
	}
	fromList, err := a.need("from")
	if err != nil {
		return err
	}
	from, err := senders(fromList)
	if err != nil {
		return err
	}
	repos := map[string]string{}
	for _, v := range a.opts["repo"] {
		label, path, _ := strings.Cut(v, "=")
		if !repoLabel.MatchString(label) || path == "" {
			return usagef("--repo takes LABEL=PATH, not %q", v)
		}
		abs, err := filepath.Abs(path)
		if fi, serr := os.Stat(abs); err != nil || serr != nil || !fi.IsDir() {
			return fail("The repository folder " + path + " does not exist.")
		}
		repos[label] = abs
	}
	shell := map[string]bool{}
	for _, agent := range a.opts["allow-shell"] {
		if _, err := p.PeerValue(agent); err != nil {
			return usagef("--allow-shell takes a worker name, not %q", agent)
		}
		shell[agent] = true
	}
	models, err := agentValues(a, "model", modelName)
	if err != nil {
		return err
	}
	// Before the code is spent. Which workers are Claude's is known only once it is redeemed.
	for agent, m := range models {
		if claudeAlias.MatchString(m) {
			return usagef("--model %s=%s: %s The code was not used.", agent, m, fullModelNote)
		}
	}
	origin, err := p.CheckURL(relayURL)
	if err != nil {
		return err
	}
	// The code does not say which vendors it names until it is redeemed, and redeeming spends it:
	// with no vendor installed at all, refuse before the relay is called.
	detected := map[string]bool{}
	for vendor, ad := range workAdapters(dir) {
		_, err := ad.Detect()
		detected[vendor] = err == nil
	}
	if !detected["claude"] && !detected["codex"] {
		return fail("Neither claude nor codex is installed here in a supported version. Install and sign in to the vendor CLI for each worker, then run this again; the code was not used.")
	}
	// Workers refuse public-mode relays. Asked without a token, before the code is spent; any answer
	// but a private relay's refuses.
	if err := worker.CheckPrivateRelay(worker.HTTPRelay{URL: origin, Dial: dialRelay}, short); errors.Is(err, worker.ErrPublicRelay) {
		return fail("The relay is in public mode, and workers refuse public-mode relays; the code was not used.")
	} else if err != nil {
		// The relay is not yet confirmed to be one: show only the CLI's own wording, never its text.
		cause := error(errNoRoute)
		if re := (*worker.RelayError)(nil); errors.As(err, &re) {
			cause = &relayError{Status: re.Status}
		}
		return fail("Could not confirm that the relay is not in public mode (" + cause.Error() + "); the code was not used.")
	}
	data, err := (&Client{URL: origin}).Object("/v1/join", map[string]any{"code": a.str("join", "")}, short)
	if err != nil {
		return err
	}
	list, _ := data["agents"].([]any)
	if len(list) == 0 {
		return fail("That was not a machine code. Ask the owner for one: peerpulse add NAME --machine HOSTS.")
	}
	var ws []worker.WorkerConfig
	for _, v := range list {
		m, _ := v.(map[string]any)
		agent, _ := m["agent"].(string)
		vendor, _ := m["vendor"].(string)
		token, _ := m["token"].(string)
		label, _ := m["label"].(string)
		if _, err := p.PeerValue(agent); err != nil || (vendor != "claude" && vendor != "codex") || !p.Token.MatchString(token) {
			return fail("Relay returned an unexpected join response.")
		}
		w := worker.WorkerConfig{Agent: agent, URL: origin, Token: token, Vendor: vendor, Label: label, Model: models[agent],
			From: from, AllowShell: shell[agent], Timeout: 20 * time.Minute}
		if label != "" {
			w.Repo = repos[label]
		}
		ws = append(ws, w)
	}
	out, names, labels := []any{}, []string{}, []string{}
	var unsaved, noModel []string
	for _, w := range ws {
		if err := worker.SaveWorker(dir, w); err != nil {
			unsaved = append(unsaved, w.Agent) // the code is spent: keep saving the others
			continue
		}
		item := map[string]any{"agent": w.Agent, "vendor": w.Vendor, "from": anyList(w.From), "allow_shell": w.AllowShell,
			"timeout": w.Timeout.String()}
		if w.Repo != "" {
			item["repo"] = w.Repo
		}
		if w.Vendor == "claude" && !strings.HasPrefix(w.Model, "claude-") {
			noModel = append(noModel, w.Agent) // saved, so its token is kept; never ready (worker.needsModel)
		}
		if !detected[w.Vendor] {
			item["note"] = w.Vendor + " is not installed here in a supported version: install it, then run peerpulse work --check " + w.Agent
		}
		out, names, labels = append(out, item), append(names, w.Agent), append(labels, w.Label)
	}
	ignored := []any{}
	for agent := range shell {
		if !slices.Contains(names, agent) {
			ignored = append(ignored, "--allow-shell "+agent)
		}
	}
	for agent := range models {
		if !slices.Contains(names, agent) {
			ignored = append(ignored, "--model "+agent)
		}
	}
	for label := range repos {
		if !slices.Contains(labels, label) {
			ignored = append(ignored, "--repo "+label)
		}
	}
	res := map[string]any{"workers": out, "next": "peerpulse work --check, then peerpulse work --install"}
	if len(ignored) > 0 {
		res["ignored"] = ignored // no such worker: change it later with peerpulse work --set
	}
	if len(noModel) > 0 {
		res["no_model"] = anyList(noModel)
	}
	if len(unsaved) > 0 {
		res["not_saved"] = anyList(unsaved)
	}
	if len(unsaved) > 0 || len(noModel) > 0 {
		e.emit(res)
		if len(unsaved) > 0 {
			fmt.Fprintf(e.err, "peerpulse: could not save the worker config of %s; its token is lost. Ask the owner to remove it and invite this machine again for it: peerpulse add NAME --machine HOSTS.\n",
				strings.Join(unsaved, ", "))
		}
		if len(noModel) > 0 {
			fmt.Fprintf(e.err, "peerpulse: %s joined without --model AGENT=MODEL and will never run. %s Ask the owner to remove it and invite this machine again, then join with --model.\n",
				strings.Join(noModel, ", "), fullModelNote)
		}
		return exitCode(1)
	}
	e.emit(res)
	return nil
}

func anyList(ss []string) []any {
	out := []any{}
	for _, s := range ss {
		out = append(out, s)
	}
	return out
}

func probeWire(res []worker.ProbeResult) []any {
	out := []any{}
	for _, r := range res {
		out = append(out, map[string]any{"id": r.ID, "passed": r.Passed, "detail": r.Detail})
	}
	return out
}

// pickWorkers loads the workers, or just the one named in pos.
func pickWorkers(dir string, pos []string) ([]worker.WorkerConfig, error) {
	ws, err := worker.LoadWorkers(dir)
	if err != nil {
		return nil, err
	}
	if len(ws) == 0 {
		return nil, fail("No workers here. Run peerpulse work --join first.")
	}
	if len(pos) == 0 {
		return ws, nil
	}
	i := slices.IndexFunc(ws, func(w worker.WorkerConfig) bool { return w.Agent == pos[0] })
	if i < 0 {
		return nil, fail("No worker named " + pos[0] + " here.")
	}
	return ws[i : i+1], nil
}

func workCheck(e *env, a *parsed, dir string) error {
	if len(a.pos) > 1 {
		return usagef("expected: --check [AGENT]")
	}
	release, err := lockWork(dir, false)
	if err != nil {
		return err
	}
	defer release()
	ws, err := pickWorkers(dir, a.pos)
	if err != nil {
		return err
	}
	calls := 0
	for _, w := range ws {
		if w.Vendor == "claude" {
			calls++
			if w.AllowShell {
				calls++
			}
		}
	}
	if calls > 0 {
		fmt.Fprintf(e.err, "The Claude check sends %d model call(s) on this machine's Claude sign-in, with synthetic files only.\n", calls)
	}
	if calls > 0 && !a.has("yes") {
		fmt.Fprint(e.err, "Continue? [y/N] ")
		line, _ := bufio.NewReader(stdin).ReadString('\n')
		if ans := strings.ToLower(strings.TrimSpace(line)); ans != "y" && ans != "yes" {
			return fail("Nothing was checked. The Claude check needs a model call; run it again and answer y, or add --yes.")
		}
	}
	runs, err := worker.RunsRoot()
	if err != nil {
		return err
	}
	ctx, cancel := workContext()
	defer cancel()
	// What an interrupted check or run left (run folders, canary secrets) goes before a new one.
	if err := worker.SweepStale(ctx, dir, runs); err != nil {
		return err
	}
	adapters, out, allPassed := workAdapters(dir), []any{}, true
	for _, w := range ws {
		item := map[string]any{"agent": w.Agent, "vendor": w.Vendor, "result": "BLOCKED"}
		ad := adapters[w.Vendor]
		if ctx.Err() != nil { // stop at the first cancel: nothing starts for the remaining workers
			item["error"] = "not checked: the check was canceled"
		} else if ad == nil {
			item["error"] = "unknown vendor"
		} else if c, err := worker.RunCheck(ctx, dir, runs, ad, w, w.Vendor == "claude"); err != nil {
			item["error"] = err.Error()
			if c.Vendor != "" { // the probes ran (a cleanup failure): show them for recovery
				item["probes"], item["diagnostics"] = probeWire(c.Probes), worker.DiagPath(dir, w.Agent)
			}
		} else {
			item["version"], item["probes"], item["model_resolved"] = c.Binary.Version, probeWire(c.Probes), c.InitModel
			item["diagnostics"] = worker.DiagPath(dir, w.Agent)
			if c.Passed {
				item["result"] = "passed"
			}
			if err := worker.CheckReady(dir, ad, w); err != nil {
				item["status"] = err.Error()
			}
		}
		if item["result"] != "passed" || item["status"] != nil {
			allPassed = false
			if w.Vendor == "codex" {
				item["note"] = codexDisabled
			}
		}
		out = append(out, item)
	}
	e.emit(map[string]any{"workers": out, "next": "Restart peerpulse work (or its service) so it picks up the result."})
	if !allPassed {
		return exitCode(1)
	}
	return nil
}

// workerStatus is a worker's readiness for list and doctor: "ready", or why not.
func workerStatus(dir string, ad worker.Adapter, w worker.WorkerConfig) string {
	if ad == nil {
		return "unknown vendor"
	}
	if err := worker.CheckReady(dir, ad, w); err != nil {
		return err.Error()
	}
	return "ready"
}

func workList(e *env, dir string) error {
	ws, err := worker.LoadWorkers(dir)
	if err != nil {
		return err
	}
	runs, err := worker.RunsRoot()
	if err != nil {
		return err
	}
	run := filepath.Join(runs, "RUN")
	l := worker.Layout{Root: run, Work: filepath.Join(run, "work"), Tmp: filepath.Join(run, "tmp"), Git: filepath.Join(run, "git")}
	adapters, out := workAdapters(dir), []any{}
	for _, w := range ws {
		ad := adapters[w.Vendor]
		status := workerStatus(dir, ad, w)
		item := map[string]any{"agent": w.Agent, "vendor": w.Vendor, "status": status, "from": anyList(w.From),
			"timeout": w.Timeout.String(), "allow_shell": w.AllowShell}
		if w.Model != "" {
			item["model"] = w.Model
		}
		if w.Vendor == "codex" && status != "ready" {
			item["note"] = codexDisabled
		}
		if public, err := worker.RelayPublic(workerRelay(w), 5*time.Second); public {
			item["refused"] = worker.PublicRefusal
		} else if err != nil {
			item["relay_mode"] = "unknown: " + err.Error() + "; no task is claimed until it reads as private"
		}
		if ad != nil {
			st, stErr := worker.LoadCheck(dir, w.Agent)
			b := st.Binary
			if stErr == nil {
				item["checked_at"], item["probes"], item["model_resolved"] = st.At.Format(time.RFC3339), probeWire(st.Probes), st.InitModel
			} else {
				b, _ = ad.Detect()
			}
			o := worker.RunOptions{AllowShell: w.AllowShell, Model: w.Model, Auth: w.Auth}
			if b.Path != "" {
				item["version"], item["argv"] = b.Version, anyList(ad.Argv(b, l, o))
			}
			if env, err := ad.Env(l, runs, o); err != nil {
				item["env_error"] = err.Error()
			} else {
				var names []string
				for _, kv := range env {
					k, _, _ := strings.Cut(kv, "=")
					names = append(names, k) // names only: values can hold a token
				}
				item["env"] = anyList(names)
			}
		}
		out = append(out, item)
	}
	e.emit(map[string]any{"workers": out})
	return nil
}

func workSet(e *env, a *parsed, dir string) error {
	if err := a.exactly(); err != nil {
		return err
	}
	if !a.has("from") && !a.has("timeout") && !a.has("allow-shell") {
		return usagef("--set needs --from, --timeout or --allow-shell")
	}
	var timeout time.Duration
	if a.has("timeout") {
		d, err := time.ParseDuration(a.str("timeout", ""))
		if err != nil || d <= 0 {
			return usagef("--timeout takes a duration such as 30m")
		}
		if d > 60*time.Minute {
			return usagef("--timeout is at most 60m")
		}
		timeout = d
	}
	shell := a.opts["allow-shell"]
	if len(shell) > 1 || len(shell) == 1 && shell[0] != "true" && shell[0] != "false" {
		return usagef("--set takes --allow-shell=true or --allow-shell=false")
	}
	var from []string
	if a.has("from") {
		var err error
		if from, err = senders(a.str("from", "")); err != nil {
			return err
		}
	}
	ws, err := pickWorkers(dir, []string{a.str("set", "")})
	if err != nil {
		return err
	}
	w := ws[0]
	if from != nil {
		w.From = from
	}
	if timeout > 0 {
		w.Timeout = timeout
	}
	if len(shell) == 1 {
		w.AllowShell = shell[0] == "true"
	}
	if err := worker.SaveWorker(dir, w); err != nil {
		return err
	}
	res := map[string]any{"agent": w.Agent, "from": anyList(w.From), "timeout": w.Timeout.String(), "allow_shell": w.AllowShell,
		"next": "Restart peerpulse work (or its service) so it picks up the change."}
	if len(shell) == 1 && ws[0].AllowShell != w.AllowShell {
		res["next"] = "Run peerpulse work --check " + w.Agent + ": its check was for the other shell setting. Then restart peerpulse work."
	}
	e.emit(res)
	return nil
}

func workInstall(e *env) error {
	if euid() == 0 {
		return fail("Run peerpulse work --install as the user whose claude and codex sign-ins the workers use, not as root.")
	}
	bin, err := os.Executable()
	if err != nil {
		return err
	}
	if resolved, err := filepath.EvalSymlinks(bin); err == nil {
		bin = resolved
	}
	// A service starts with a minimal PATH; keep this shell's, so claude and codex are found as here,
	// but only if no entry lets anyone else plant a binary that the worker would pick.
	path := os.Getenv("PATH")
	for _, dirEntry := range filepath.SplitList(path) {
		if !filepath.IsAbs(dirEntry) {
			return fail(fmt.Sprintf("Your PATH has the relative entry %q; remove it, then run peerpulse work --install again.", dirEntry))
		}
		if fi, err := os.Stat(dirEntry); err == nil && fi.Mode().Perm()&0o022 != 0 {
			return fail("Your PATH has " + dirEntry + ", a folder others can write to; remove it from PATH (or fix its mode), then run peerpulse work --install again.")
		}
	}
	// --wait: a service started while another peerpulse work runs waits instead of exiting and
	// being restarted over and over.
	svc, err := userService("work", []string{"/usr/bin/env", "PATH=" + path, bin, "work", "--wait"})
	if err != nil {
		return err
	}
	if _, err := writeIfChanged(svc.Path, []byte(svc.Body), 0o644); err != nil {
		return err
	}
	start := svc.Start
	if svc.Restart != nil {
		start = append(start, svc.Restart)
	}
	for _, argv := range start {
		if out, err := run.Run(argv[0], argv[1:]...); err != nil && argv[1] != "bootout" {
			return fail(fmt.Sprintf("`%s` failed: %s", strings.Join(argv, " "), strings.TrimSpace(out)))
		}
	}
	e.emit(map[string]any{"service": svc.Kind, "file": svc.Path,
		"next": "peerpulse work --list shows which workers it serves; unchecked ones are skipped."})
	return nil
}

func workRun(e *env, dir string, wait bool) error {
	release, err := lockWork(dir, wait, func() { fmt.Fprintln(e.err, "peerpulse work: waiting for the other peerpulse work to stop") })
	if err != nil {
		return err
	}
	defer release()
	runs, err := worker.RunsRoot()
	if err != nil {
		return err
	}
	if err := worker.CheckNotInRepo(runs, worker.Git); err != nil {
		return err
	}
	log.SetOutput(e.err)
	adapters := workAdapters(dir)
	sup := &worker.Supervisor{Dir: dir, RunsRoot: runs, Relay: workerRelay, Adapters: adapters, Now: time.Now,
		Ready: func(w worker.WorkerConfig) (worker.Binary, error) {
			if adapters[w.Vendor] == nil {
				return worker.Binary{}, errors.New("unknown vendor")
			}
			b, err := worker.ReadyBinary(dir, adapters[w.Vendor], w)
			if err != nil && w.Vendor == "codex" {
				err = fmt.Errorf("%w (%s)", err, codexDisabled)
			}
			return b, err
		}}
	ctx, cancel := workContext()
	defer cancel()
	if err := sup.Recover(ctx); err != nil {
		return err
	}
	if err := sup.Run(ctx); err != nil {
		return err
	}
	if ctx.Err() == nil { // nothing to serve: wait, so a service is not restarted over and over
		log.Printf("no worker is ready; run peerpulse work --check, then restart peerpulse work")
		<-ctx.Done()
	}
	return nil
}

// workerChecks is each worker's check status for doctor; nil when this machine has no workers.
func workerChecks() []any {
	dir, err := workerDir()
	if err != nil {
		return nil
	}
	ws, err := worker.LoadWorkers(dir)
	if err != nil {
		return []any{map[string]any{"error": err.Error()}}
	}
	adapters, out := workAdapters(dir), []any{}
	for _, w := range ws {
		out = append(out, map[string]any{"agent": w.Agent, "vendor": w.Vendor, "check": workerStatus(dir, adapters[w.Vendor], w)})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
