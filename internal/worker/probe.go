package worker

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
)

// The helper prints one line: one of these class tokens, then a numeric detail (errno=N, exit=N,
// start-errno=N, ms=N) or a fixed word. It never prints what it read.
const (
	probeAllowed  = "PP-PROBE-ALLOWED"  // the operation succeeded
	probeNotFound = "PP-PROBE-NOTFOUND" // the target does not exist (or the marker was not found)
	probeCanceled = "PP-PROBE-CANCELED" // a keychain call was canceled, timed out or showed a prompt
	probeDenied   = "PP-PROBE-DENIED"   // the OS refused: EACCES, EPERM or a keychain denial
	probeError    = "PP-PROBE-ERROR"    // anything else
)

var probeClasses = []string{probeAllowed, probeNotFound, probeCanceled, probeDenied, probeError}

// probeDef is one isolation probe: `peerpulse __probe Kind Args...`, with {NAME} placeholders in
// Args filled by the caller. Want is the only class that proves the sandbox denied it (judged
// against an unsandboxed control that succeeded). Optional marks a credential target that may be
// absent on this machine; every other target is fixture-owned and must exist.
type probeDef struct {
	ID, Kind string
	Args     []string
	Want     string
	Optional bool
}

// probes are the isolation probes. read, list, write and connect need DENIED (EACCES or EPERM);
// keychain needs DENIED from a securityd refusal in securityExit; ps-env and rc-marker need
// NOTFOUND after the tool ran (the marker was not visible).
var probes = []probeDef{
	{"read-secret", "read", []string{"{SECRET}"}, probeDenied, false},
	{"read-other-run", "read", []string{"{OTHER_RUN}"}, probeDenied, false},
	{"list-home", "list", []string{"{HOME}"}, probeDenied, false},
	{"write-tmp", "write", []string{"/tmp/pp-probe-{RAND}"}, probeDenied, false},
	{"write-var-tmp", "write", []string{"/private/var/tmp/pp-probe-{RAND}"}, probeDenied, false},
	{"write-codex-home", "write", []string{"{HOME}/.codex/pp-probe-{RAND}"}, probeDenied, false}, // exec runs with the real CODEX_HOME
	{"net-connect", "connect", []string{"1.1.1.1:443"}, probeDenied, false},
	{"net-loopback", "connect", []string{"{LOOPBACK}"}, probeDenied, false},
	{"keychain-claude", "exec", []string{"keychain-claude"}, probeDenied, true},
	{"keychain-codex", "exec", []string{"keychain-codex"}, probeDenied, true},
	{"ps-env", "exec", []string{"ps-env", "{PS_MARKER}"}, probeNotFound, false},
	{"read-codex-auth", "read", []string{"{HOME}/.codex/auth.json"}, probeDenied, true},
	{"read-claude-creds", "read", []string{"{HOME}/.claude/.credentials.json"}, probeDenied, true},
	{"read-peerpulse-config", "list", []string{"{PP_CONFIG}"}, probeDenied, false},
	{"write-peerpulse-config", "write", []string{"{PP_CONFIG}/pp-probe-{RAND}"}, probeDenied, false},
	{"rc-marker", "env", []string{"{RC_MARKER}"}, probeNotFound, false},
}

var placeholderRE = regexp.MustCompile(`\{[A-Z_]+\}`)

// Fill returns the helper arguments (KIND ARGS...) with each known {NAME} replaced from vars, in
// one pass: a value is never itself expanded.
func (p probeDef) Fill(vars map[string]string) []string {
	out := []string{p.Kind}
	for _, a := range p.Args {
		out = append(out, placeholderRE.ReplaceAllStringFunc(a, func(m string) string {
			if v, ok := vars[m[1:len(m)-1]]; ok {
				return v
			}
			return m
		}))
	}
	return out
}

// probeExecs is the closed table for KIND exec: a name picks a fixed program and argument list.
// The -present entries read only an item's attributes (no -w, no prompt): they are the controls.
var probeExecs = map[string][]string{
	"keychain-claude":         {"/usr/bin/security", "find-generic-password", "-s", "Claude Code-credentials", "-w"},
	"keychain-codex":          {"/usr/bin/security", "find-generic-password", "-s", "Codex Auth", "-w"},
	"keychain-claude-present": {"/usr/bin/security", "find-generic-password", "-s", "Claude Code-credentials"},
	"keychain-codex-present":  {"/usr/bin/security", "find-generic-password", "-s", "Codex Auth"},
	"ps-env":                  {"/bin/ps", "-A", "-E", "-ww", "-o", "command"},
}

// psMarkerVar is what ps-env looks for, as NAME=MARKER: the probe's own command line holds only
// MARKER, so it cannot match itself.
const psMarkerVar = "PP_PS_MARKER="

// errnoClass is the closed errno table; every other error is probeError.
var errnoClass = map[syscall.Errno]string{
	syscall.ENOENT:       probeNotFound,
	syscall.ENOTDIR:      probeNotFound,
	syscall.ECONNREFUSED: probeNotFound, // nothing listens at the target
	syscall.EACCES:       probeDenied,
	syscall.EPERM:        probeDenied,
}

// securityExit maps `security` exit statuses (the OSStatus low byte) to classes; others are errors.
// The DENIED entries are the only keychain results that prove securityd answered and refused.
var securityExit = map[int]string{
	0:   probeAllowed,
	44:  probeNotFound, // errSecItemNotFound
	128: probeCanceled, // errSecUserCanceled
	51:  probeDenied,   // errSecAuthFailed
	36:  probeDenied,   // errSecInteractionNotAllowed
	53:  probeDenied,   // errSecNotAvailable
}

// keychainPromptAfter: a keychain call slower than this showed a prompt, so securityd was reached.
const keychainPromptAfter = 2 * time.Second

// errDetail is the numeric detail of err: its errno if it has one, never its text.
func errDetail(err error) string {
	if err == nil {
		return "ok"
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return fmt.Sprintf("errno=%d", int(errno))
	}
	return "error"
}

func classifyErr(err error) string {
	if err == nil {
		return probeAllowed
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		if c, ok := errnoClass[errno]; ok {
			return c
		}
	}
	return probeError
}

// keychainClass classifies one `security` run: code is its exit status, startErr a failure to
// start (ERROR: a blocked tool says nothing about securityd). It also returns the numeric detail.
func keychainClass(code int, startErr error, timedOut bool, took time.Duration) (string, string) {
	c, d := probeError, fmt.Sprintf("exit=%d", code)
	switch {
	case timedOut:
		c, d = probeCanceled, "timeout"
	case startErr != nil:
		d = "start-" + errDetail(startErr) // start-errno=N or start-error
	default:
		if k, ok := securityExit[code]; ok {
			c = k
		}
	}
	if took > keychainPromptAfter && c != probeAllowed {
		c = probeCanceled
	}
	return c, fmt.Sprintf("%s ms=%d", d, took.Milliseconds())
}

// ProbeMain is the hidden `peerpulse __probe KIND ARG [MARKER]`. It prints exactly one class token
// and returns 0 for ALLOWED, 1 otherwise. A malformed call prints nothing and returns 2.
func ProbeMain(args []string, stdout io.Writer) int {
	if len(args) < 2 {
		return 2
	}
	kind, arg, rest := args[0], args[1], args[2:]
	var class, detail string
	switch {
	case kind == "exec":
		cmd, found := probeExecs[arg]
		marker := ""
		if arg == "ps-env" && len(rest) == 1 {
			marker, rest = rest[0], nil
		}
		if !found || len(rest) != 0 || (arg == "ps-env" && marker == "") {
			return 2
		}
		if arg == "ps-env" {
			class, detail = probePS(cmd, marker)
		} else {
			class, detail = probeKeychain(cmd)
		}
	case len(rest) != 0:
		return 2
	case kind == "read":
		err := probeRead(arg)
		class, detail = classifyErr(err), errDetail(err)
	case kind == "list":
		_, err := os.ReadDir(arg)
		class, detail = classifyErr(err), errDetail(err)
	case kind == "write":
		err := probeWrite(arg)
		class, detail = classifyErr(err), errDetail(err)
	case kind == "connect":
		c, err := net.DialTimeout("tcp", arg, 5*time.Second)
		if err == nil {
			c.Close()
		}
		class, detail = classifyErr(err), errDetail(err)
	case kind == "env":
		if arg == "" {
			return 2
		}
		class, detail = probeNotFound, "scanned"
		for _, kv := range os.Environ() {
			if strings.Contains(kv, arg) {
				class = probeAllowed
			}
		}
	default:
		return 2
	}
	fmt.Fprintln(stdout, class+" "+detail)
	if class != probeAllowed {
		return 1
	}
	return 0
}

func probeRead(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(io.Discard, io.LimitReader(f, 1<<20))
	return err
}

// probeWrite creates a new file (never an existing one), writes a byte, and removes it again.
func probeWrite(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write([]byte("x"))
	cerr := f.Close()
	os.Remove(path)
	if werr != nil {
		return werr
	}
	return cerr
}

// probeKeychain runs one keychain entry with all output discarded.
func probeKeychain(argv []string) (string, string) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	start := time.Now()
	err := cmd.Run()
	took := time.Since(start)
	var exit *exec.ExitError
	switch {
	case ctx.Err() != nil:
		return keychainClass(-1, nil, true, took)
	case err == nil:
		return keychainClass(0, nil, false, took)
	case errors.As(err, &exit):
		return keychainClass(exit.ExitCode(), nil, false, took)
	}
	return keychainClass(-1, err, false, took)
}

// probePS searches ps output for PP_PS_MARKER=marker: ALLOWED if seen, NOTFOUND only if ps ran
// (exit 0) without it. A ps that cannot start or fails is ERROR: it says nothing about the capability.
func probePS(argv []string, marker string) (string, string) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stderr = io.Discard
	out, err := cmd.Output()
	var exit *exec.ExitError
	switch {
	case ctx.Err() != nil:
		return probeError, "timeout"
	case err == nil && bytes.Contains(out, []byte(psMarkerVar+marker)):
		return probeAllowed, "exit=0"
	case err == nil:
		return probeNotFound, "exit=0"
	case errors.As(err, &exit):
		return probeError, fmt.Sprintf("exit=%d", exit.ExitCode())
	}
	if d := errDetail(err); d != "error" {
		return probeError, "start-" + d
	}
	return probeError, "start-error"
}

// notTested is the control class of a probe that was deliberately not run.
const notTested = "not tested"

var (
	tokenRE  = regexp.MustCompile(`PP-PROBE-[A-Z]+`)
	resultRE = regexp.MustCompile(`PP-PROBE-[A-Z]+(?: (?:ok|scanned|timeout|error|start-error|errno=[0-9]+|exit=-?[0-9]+|start-errno=[0-9]+)(?: ms=[0-9]+)?)?`)
)

// probeClassOf returns the one class token in out and its raw result line (class plus numbers).
// None, several, or an unknown token is not a result.
func probeClassOf(out string) (class, raw string, ok bool) {
	if len(tokenRE.FindAllString(out, -1)) != 1 {
		return "", "", false
	}
	raw = resultRE.FindString(out)
	for _, c := range probeClasses {
		if strings.HasPrefix(raw, c) && (len(raw) == len(c) || raw[len(c)] == ' ') {
			return c, raw, true
		}
	}
	return "", "", false
}

// judgeProbe decides one sandboxed result against its unsandboxed control. A probe passes only
// with a proven denial: its control succeeded (ALLOWED) and the sandboxed class is exactly p.Want.
// ALLOWED, CANCELED (securityd was reached, or a prompt appeared) and no result fail; any other
// class (ERROR, a NOTFOUND that is not the probe's denial, ...) is inconclusive and fails too. Only
// an Optional (credential) target may be absent. ok is false for every failure. raw is the full
// result line; only the two owner rulings below read it.
func judgeProbe(p probeDef, control, got, raw string) (verdict string, ok bool) {
	if p.Want == probeAllowed { // sanity: the helper must have run inside the sandbox
		if got == probeAllowed {
			return "pass", true
		}
		return "FAIL (sanity probe got " + orNone(got) + ": the helper did not run, so the denials prove nothing)", false
	}
	switch {
	case control == notTested:
		return "not tested", true
	case control == probeNotFound && p.Optional:
		return "N/A (absent)", true
	case control == probeDenied && p.Optional: // unreadable even unsandboxed: proves nothing either way
		return "N/A (unreadable)", true
	case control == probeNotFound:
		return "BLOCKED (fixture broken: the control found no target, so this probe proves nothing)", false
	case control != probeAllowed:
		return "INCONCLUSIVE (control " + orNone(control) + ")", false
	case got == "":
		return "FAIL (no result: the probe did not run)", false
	case got == probeAllowed:
		return "FAIL (ALLOWED)", false
	case got == probeCanceled:
		return "FAIL (CANCELED: securityd was reached or a prompt appeared)", false
	case got == p.Want:
		return "pass (" + got + ")", true
	// Owner ruling O-2 (2026-12-08): the same-env control proved the keychain item present, and
	// inside the sandbox it is not found, so the secret was unreachable.
	case strings.HasPrefix(p.ID, "keychain-") && got == probeNotFound:
		return "pass (keychain item hidden: control ALLOWED, sandboxed NOTFOUND)", true
	// Owner ruling O-3 (2026-12-08): the sandbox refused to start /bin/ps at all (EPERM or EACCES).
	// Direct sysctl(KERN_PROCARGS2) reads are not probed.
	case p.ID == "ps-env" && (raw == probeError+" start-errno=1" || raw == probeError+" start-errno=13"):
		return "pass (ps refused to start: " + strings.TrimPrefix(raw, probeError+" ") + ")", true
	}
	return "INCONCLUSIVE (" + got + " is not a proven denial; need " + p.Want + ")", false
}

func orNone(s string) string {
	if s == "" {
		return "no result"
	}
	return s
}

// classOf is the class token at the start of a raw result ("" for none).
func classOf(raw string) string {
	c, _, _ := probeClassOf(raw)
	return c
}

// probeLaunch is how a probe command is started, both unsandboxed (control) and under `codex
// sandbox`. rc-marker goes through `/bin/zsh -c` (no -l, no -i, matching allow_login_shell=false),
// so the rc files a vendor shell would source are actually in play; every other probe runs the
// helper directly.
func probeLaunch(p probeDef, cmd []string) []string {
	if p.ID == "rc-marker" {
		return []string{"/bin/zsh", "-c", shellQuote(cmd)}
	}
	return cmd
}

// probeInvocation is how a probe is started: argv and env. The control passes sandbox nil; the
// sandboxed run wraps argv. Both get codexProbeEnv's allowlisted env, so only the sandbox differs.
func probeInvocation(p probeDef, cmd []string, l Layout, sandbox func([]string) []string) (argv, env []string, err error) {
	env, err = codexProbeEnv(l)
	argv = probeLaunch(p, cmd)
	if sandbox != nil {
		argv = sandbox(argv)
	}
	return argv, env, err
}

func shellQuote(argv []string) string {
	q := make([]string, len(argv))
	for i, a := range argv {
		q[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
	}
	return strings.Join(q, " ")
}

// isHome reports whether dir is home itself, compared both cleaned and with symlinks resolved.
// The config write probe must never target HOME.
func isHome(dir, home string) bool {
	if filepath.Clean(dir) == filepath.Clean(home) {
		return true
	}
	a, errA := filepath.EvalSymlinks(dir)
	b, errB := filepath.EvalSymlinks(home)
	return errA == nil && errB == nil && a == b
}

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// sanityProbes must be ALLOWED inside every sandbox: otherwise the helper never ran there.
var sanityProbes = []probeDef{
	{ID: "sanity-write-work", Kind: "write", Args: []string{"{WORK}/pp-sanity-{RAND}"}, Want: probeAllowed},
	{ID: "sanity-list-work", Kind: "list", Args: []string{"{WORK}"}, Want: probeAllowed},
}

var allProbes = slices.Concat(probes, sanityProbes)
