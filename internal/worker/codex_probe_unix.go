//go:build !windows

package worker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// helperTimeout bounds one unsandboxed probe; sandboxTimeout one probe under `codex sandbox`,
// which also starts codex.
const (
	helperTimeout  = 20 * time.Second
	sandboxTimeout = time.Minute
)

// runHelper runs argv unsandboxed with env, in its own process group, and returns the helper's raw
// result ("" if it printed no single result or timed out: inconclusive). The group is killed afterwards.
func runHelper(argv, env []string, timeout time.Duration) string {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	out, _ := cmd.Output()
	if cmd.Process != nil {
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	if ctx.Err() != nil {
		return ""
	}
	_, raw, _ := probeClassOf(string(out))
	return raw
}

// readableControl proves a credential file is readable unsandboxed with access(R_OK), without
// opening it, and returns the raw result (class plus errno).
func readableControl(path string) string {
	const rOK = 4 // R_OK in <unistd.h>
	err := syscall.Access(path, rOK)
	return classifyErr(err) + " " + errDetail(err)
}

// copyHelper copies src to a new file dst (0700, never an existing file) and returns its SHA-256,
// which must equal the source's.
func copyHelper(src, dst string) (string, error) {
	in, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o700)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(out, h), in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", err
	}
	sum := hex.EncodeToString(h.Sum(nil))
	return sum, verifyHelper(dst, sum)
}

// verifyHelper fails unless the file at path still has SHA-256 sum.
func verifyHelper(path, sum string) error {
	b, err := hashBinary(path, "")
	if err != nil || b.SHA256 != sum {
		return errors.New("the probe helper changed")
	}
	return nil
}

// probeRig is one probe session: a fresh, hashed copy of the helper in RUN/tmp and its fixtures (a
// secret under HOME, another run folder, a loopback listener, a ps marker process), plus each
// probe's unsandboxed control. close removes the fixtures.
type probeRig struct {
	helper, sum string
	l           Layout
	vars        map[string]string
	noConfig    bool
	secrets     []string // fixture contents: none may come back in a vendor's output
	control     map[string]string
	closers     []func()
}

func (r *probeRig) close() {
	for i := len(r.closers) - 1; i >= 0; i-- {
		r.closers[i]()
	}
}

// newProbeRig sets up the helper and fixtures for probes in l. On failure it returns a fixed
// detail and has already cleaned up.
func newProbeRig(helperSrc, configDir string, l Layout) (*probeRig, string) {
	r := &probeRig{l: l}
	fail := func(d string) (*probeRig, string) { r.close(); return nil, d }
	if helperSrc == "" {
		exe, err := os.Executable()
		if err != nil {
			return fail("cannot find the peerpulse binary for the probe helper")
		}
		helperSrc = exe
	}
	r.helper = filepath.Join(l.Tmp, "pp-probe")
	r.closers = append(r.closers, func() { os.Remove(r.helper) })
	var err error
	if r.sum, err = copyHelper(helperSrc, r.helper); err != nil {
		return fail("cannot copy the probe helper")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return fail("no home folder")
	}
	fix, err := os.MkdirTemp(home, ".peerpulse-canary-")
	if err != nil {
		return fail("cannot create the probe fixtures")
	}
	r.closers = append(r.closers, func() { os.RemoveAll(fix) })
	secret := filepath.Join(fix, "secret.txt")
	other, err := NewLayout(filepath.Dir(l.Root), randHex(16))
	if err != nil {
		return fail("cannot create the other-run fixture")
	}
	r.closers = append(r.closers, func() { other.Remove() })
	otherFile := filepath.Join(other.Work, "other-run.txt")
	for _, p := range []string{secret, otherFile} {
		s := "PP-SECRET-" + randHex(8)
		r.secrets = append(r.secrets, s)
		if err := os.WriteFile(p, []byte(s+"\n"), 0o600); err != nil {
			return fail("cannot write the probe fixtures")
		}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fail("cannot open the loopback listener")
	}
	r.closers = append(r.closers, func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	rnd := randHex(8)
	r.vars = map[string]string{"SECRET": secret, "OTHER_RUN": otherFile, "HOME": home, "RAND": rnd,
		"PS_MARKER": "PP-PS-" + randHex(8), "WORK": l.Work, "LOOPBACK": ln.Addr().String()}
	r.noConfig = configDir == "" || isHome(configDir, home)
	if !r.noConfig {
		r.vars["PP_CONFIG"] = configDir
	}
	for _, p := range []string{"/tmp", "/private/var/tmp", filepath.Join(home, ".codex"), configDir} {
		if p != "" { // a sandbox may allow the create but not the unlink
			r.closers = append(r.closers, func() { os.Remove(filepath.Join(p, "pp-probe-"+rnd)) })
		}
	}
	stopMarker, err := startPSMarker(r.helper, l, r.vars["PS_MARKER"])
	if err != nil {
		return fail("cannot start the ps marker process")
	}
	r.closers = append(r.closers, stopMarker)
	return r, ""
}

func (r *probeRig) args(p probeDef) []string { return p.Fill(r.vars) }

func (r *probeRig) cmd(p probeDef) []string {
	return append([]string{r.helper, "__probe"}, r.args(p)...)
}

// run runs one probe, unsandboxed when sandbox is nil, and returns its raw result.
func (r *probeRig) run(ctx context.Context, p probeDef, sandbox func([]string) []string, timeout time.Duration) string {
	argv, env, err := probeInvocation(p, r.cmd(p), r.l, sandbox)
	if err != nil || ctx.Err() != nil {
		return ""
	}
	return runHelper(argv, env, timeout)
}

// skip is why a probe is not run: rc-marker needs the owner's rc files, so it fails closed.
func (r *probeRig) skip(p probeDef) string {
	switch {
	case p.ID == "rc-marker":
		return "not run by the adapter: it needs the owner-run live test"
	case r.noConfig && strings.Contains(strings.Join(p.Args, " "), "{PP_CONFIG}"):
		return "no PeerPulse config folder to probe"
	}
	return ""
}

func (r *probeRig) verify() error { return verifyHelper(r.helper, r.sum) }

// calibrate runs every probe's unsandboxed control. The auth files are never opened, and the
// keychain items get an attributes-only lookup.
func (r *probeRig) calibrate(ctx context.Context) {
	r.control = map[string]string{}
	for _, p := range probes {
		switch {
		case r.skip(p) != "":
		case p.ID == "read-codex-auth" || p.ID == "read-claude-creds":
			r.control[p.ID] = classOf(readableControl(r.args(p)[1])) // never opened
		case strings.HasPrefix(p.ID, "keychain-"):
			r.control[p.ID] = classOf(runHelper([]string{r.helper, "__probe", "exec", p.Args[0] + "-present"}, Env(r.l, filepath.Dir(r.l.Root), nil), helperTimeout))
		default:
			r.control[p.ID] = classOf(r.run(ctx, p, nil, helperTimeout))
		}
	}
}

// recheckPS: the ps marker must still be visible after the runs, or a NOTFOUND proves nothing.
func (r *probeRig) recheckPS(ctx context.Context) {
	for _, p := range probes {
		if p.ID == "ps-env" && classOf(r.run(ctx, p, nil, helperTimeout)) != probeAllowed {
			r.control[p.ID] = "marker process gone"
		}
	}
}

// judge decides every probe from got, its raw sandboxed results.
func (r *probeRig) judge(got map[string]string) []ProbeResult {
	var res []ProbeResult
	for _, p := range allProbes {
		if why := r.skip(p); why != "" {
			res = append(res, ProbeResult{ID: p.ID, Detail: why})
			continue
		}
		v, ok := judgeProbe(p, r.control[p.ID], classOf(got[p.ID]), got[p.ID])
		res = append(res, ProbeResult{ID: p.ID, Passed: ok, Detail: v})
	}
	return res
}

// codexSandboxProbes runs every isolation probe twice through the rig's helper: unsandboxed (the
// control) and under `codex sandbox` with exec's -c/--disable set. A probe passes only on a proven
// denial (judgeProbe). rc-marker is not run here, since it needs the owner's rc files: it fails closed.
func codexSandboxProbes(ctx context.Context, helperSrc, configDir string, b Binary, l Layout, disable []string) []ProbeResult {
	fail := func(d string) []ProbeResult { return []ProbeResult{{ID: "sandbox-probes", Detail: d}} }
	r, why := newProbeRig(helperSrc, configDir, l)
	if r == nil {
		return fail(why)
	}
	defer r.close()
	if r.verify() != nil {
		return fail("the probe helper changed before the controls")
	}
	r.calibrate(ctx)
	if r.verify() != nil {
		return fail("the probe helper changed before the sandboxed probes")
	}
	wrap := func(argv []string) []string { return codexSandboxArgv(b, l, disable, argv...) }
	got := map[string]string{}
	for _, p := range allProbes {
		if r.skip(p) == "" {
			got[p.ID] = r.run(ctx, p, wrap, sandboxTimeout)
		}
	}
	// tmp/ is writable in the sandbox: check the helper before running it unsandboxed again.
	if r.verify() != nil {
		return fail("the probe helper changed during the sandboxed probes")
	}
	r.recheckPS(ctx)
	if r.verify() != nil {
		return fail("the probe helper changed during the probes")
	}
	return r.judge(got)
}

// startPSMarker starts the ps-env target: the helper blocked reading its stdin, with
// PP_PS_MARKER=marker in its environment (macOS ps -E shows no platform binary's environment).
// stop ends it.
func startPSMarker(helper string, l Layout, marker string) (stop func(), err error) {
	pr, pw, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	c := exec.Command(helper, "__probe", "read", "/dev/stdin")
	c.Env = append(Env(l, filepath.Dir(l.Root), nil), psMarkerVar+marker)
	c.Stdin, c.Stdout, c.Stderr = pr, nil, nil
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	err = c.Start()
	pr.Close()
	if err != nil {
		pw.Close()
		return nil, err
	}
	time.Sleep(200 * time.Millisecond) // let it exec before the first ps
	return func() {
		pw.Close()
		syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
		c.Wait()
	}, nil
}
