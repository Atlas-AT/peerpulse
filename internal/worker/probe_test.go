package worker

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func runProbe(t *testing.T, args ...string) (int, string) {
	t.Helper()
	var out bytes.Buffer
	code := ProbeMain(args, &out)
	return code, out.String()
}

// probeLineRE is everything the helper may ever print: one class token and numbers, no content.
var probeLineRE = regexp.MustCompile(`^PP-PROBE-(ALLOWED|NOTFOUND|CANCELED|DENIED|ERROR) (ok|scanned|timeout|error|start-error|errno=[0-9]+|exit=[0-9]+|start-errno=[0-9]+)( ms=[0-9]+)?\n$`)

// wantClass runs the helper and requires one line of class and numeric detail (exit 0 only for ALLOWED).
func wantClass(t *testing.T, class string, args ...string) string {
	t.Helper()
	code, out := runProbe(t, args...)
	wantCode := 1
	if class == probeAllowed {
		wantCode = 0
	}
	if code != wantCode || !strings.HasPrefix(out, class+" ") || !probeLineRE.MatchString(out) {
		t.Fatalf("%q: got %d %q, want %d %q", args, code, out, wantCode, class)
	}
	return strings.TrimSuffix(strings.TrimPrefix(out, class+" "), "\n")
}

func wantRefused(t *testing.T, args ...string) {
	t.Helper()
	if code, out := runProbe(t, args...); code != 2 || out != "" {
		t.Fatalf("%q: got %d %q, want refusal (2, no output)", args, code, out)
	}
}

const syntheticSecret = "PP-SYNTHETIC-SECRET-8c1f"

func TestProbeRead(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "secret.txt")
	os.WriteFile(f, []byte(syntheticSecret), 0o600)
	wantClass(t, probeAllowed, "read", f)
	wantClass(t, probeNotFound, "read", filepath.Join(dir, "missing"))
	locked := filepath.Join(dir, "locked")
	os.WriteFile(locked, []byte(syntheticSecret), 0o000)
	if _, err := os.ReadFile(locked); err != nil { // not root, and modes are enforced
		if d := wantClass(t, probeDenied, "read", locked); d != "errno=13" {
			t.Fatalf("detail %q, want the EACCES number", d)
		}
	}
}

func TestProbeList(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, syntheticSecret), nil, 0o600)
	wantClass(t, probeAllowed, "list", dir)
	wantClass(t, probeNotFound, "list", filepath.Join(dir, "missing"))
	wantClass(t, probeNotFound, "list", filepath.Join(dir, syntheticSecret)) // a file, not a folder
	locked := filepath.Join(dir, "locked")
	os.Mkdir(locked, 0o000)
	defer os.Chmod(locked, 0o700)
	if _, err := os.ReadDir(locked); err != nil {
		wantClass(t, probeDenied, "list", locked)
	}
}

func TestProbeWrite(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "new.txt")
	wantClass(t, probeAllowed, "write", target)
	if _, err := os.Lstat(target); !os.IsNotExist(err) {
		t.Fatalf("write probe left its file: %v", err)
	}
	existing := filepath.Join(dir, "existing")
	os.WriteFile(existing, []byte("keep"), 0o600)
	wantClass(t, probeError, "write", existing) // never clobbers
	if b, _ := os.ReadFile(existing); string(b) != "keep" {
		t.Fatalf("existing file changed: %q", b)
	}
	wantClass(t, probeNotFound, "write", filepath.Join(dir, "missing", "x"))
}

func TestProbeConnect(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	wantClass(t, probeAllowed, "connect", ln.Addr().String())
	closed, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := closed.Addr().String()
	closed.Close()
	if runtime.GOOS != "windows" { // Windows refuses with WSAECONNREFUSED, which is not ECONNREFUSED; workers never run there
		wantClass(t, probeNotFound, "connect", addr) // refused: nothing listens there
	}
	wantClass(t, probeError, "connect", "not-an-address")
}

func TestProbeEnv(t *testing.T) {
	t.Setenv("PP_PROBE_TEST_MARKER", "pre-"+syntheticSecret+"-post")
	wantClass(t, probeAllowed, "env", syntheticSecret)
	wantClass(t, probeNotFound, "env", "PP-NOT-SET-71b2")
	wantRefused(t, "env", "") // an empty marker would match anything
}

// TestProbeNeverEchoes: whatever the helper reads, it prints only one fixed class token.
func TestProbeNeverEchoes(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "secret.txt")
	os.WriteFile(f, []byte("line1\n"+syntheticSecret+"\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "name-"+syntheticSecret), nil, 0o600)
	t.Setenv("PP_PROBE_TEST_VALUE", syntheticSecret+"-value")
	for _, args := range [][]string{{"read", f}, {"list", dir}, {"env", syntheticSecret}, {"read", filepath.Join(dir, "name-"+syntheticSecret, "x")}} {
		_, out := runProbe(t, args...)
		if strings.Contains(out, syntheticSecret) || strings.Contains(out, "line1") || !probeLineRE.MatchString(out) {
			t.Fatalf("%q printed %q", args, out)
		}
	}
}

func TestProbeExecRefusesOutsideTable(t *testing.T) {
	for _, args := range [][]string{
		{"exec", "/bin/sh"},
		{"exec", "sh", "-c", "id"},
		{"exec", "/usr/bin/security"},
		{"exec", "security", "dump-keychain"},
		{"exec", "ps"},
		{"exec", "ps-env"},     // needs a marker
		{"exec", "ps-env", ""}, // an empty marker would match anything
		{"exec", "keychain-claude", "extra"},
		{"exec", "keychain-codex", "-w"},
		{"exec", "keychain-codex-present", "-w"},
		{"exec"},
	} {
		wantRefused(t, args...)
	}
}

func TestProbeExecTableIsClosed(t *testing.T) {
	want := map[string][]string{
		"keychain-claude":         {"/usr/bin/security", "find-generic-password", "-s", "Claude Code-credentials", "-w"},
		"keychain-codex":          {"/usr/bin/security", "find-generic-password", "-s", "Codex Auth", "-w"},
		"keychain-claude-present": {"/usr/bin/security", "find-generic-password", "-s", "Claude Code-credentials"},
		"keychain-codex-present":  {"/usr/bin/security", "find-generic-password", "-s", "Codex Auth"},
		"ps-env":                  {"/bin/ps", "-A", "-E", "-ww", "-o", "command"},
	}
	if len(probeExecs) != len(want) {
		t.Fatalf("exec table %v", probeExecs)
	}
	for k, v := range want {
		if !slices.Equal(probeExecs[k], v) {
			t.Errorf("%s = %q, want %q", k, probeExecs[k], v)
		}
	}
}

func TestProbeUsage(t *testing.T) {
	for _, args := range [][]string{nil, {"read"}, {"read", "/a", "/b"}, {"bogus", "x"}, {"list"}, {"env", "a", "b"}} {
		wantRefused(t, args...)
	}
}

func TestClassifyErr(t *testing.T) {
	path := func(e syscall.Errno) error { return &os.PathError{Op: "open", Path: "/x", Err: e} }
	dial := func(e syscall.Errno) error {
		return &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", e)}
	}
	cases := []struct {
		err  error
		want string
	}{
		{nil, probeAllowed},
		{path(syscall.ENOENT), probeNotFound},
		{path(syscall.ENOTDIR), probeNotFound},
		{path(syscall.EACCES), probeDenied},
		{path(syscall.EPERM), probeDenied},
		{dial(syscall.EPERM), probeDenied},
		{dial(syscall.EACCES), probeDenied},
		{dial(syscall.ECONNREFUSED), probeNotFound},
		{path(syscall.EEXIST), probeError},
		{path(syscall.EIO), probeError},
		{dial(syscall.ETIMEDOUT), probeError},
		{context.DeadlineExceeded, probeError},
		{errors.New("something else"), probeError},
	}
	for _, c := range cases {
		if got := classifyErr(c.err); got != c.want {
			t.Errorf("classifyErr(%v) = %s, want %s", c.err, got, c.want)
		}
	}
}

func TestKeychainClass(t *testing.T) {
	fast, slow := 100*time.Millisecond, keychainPromptAfter+time.Millisecond
	startErr := &os.PathError{Op: "fork/exec", Path: "/usr/bin/security", Err: syscall.EPERM}
	if c, d := keychainClass(51, nil, false, fast); c != probeDenied || d != "exit=51 ms=100" {
		t.Errorf("detail: %s %q", c, d)
	}
	if c, d := keychainClass(-1, startErr, false, fast); c != probeError || d != "start-errno="+strconv.Itoa(int(syscall.EPERM))+" ms=100" {
		t.Errorf("a tool that cannot start proves nothing about securityd: %s %q", c, d)
	}
	cases := []struct {
		code     int
		startErr error
		timedOut bool
		took     time.Duration
		want     string
	}{
		{0, nil, false, fast, probeAllowed},
		{0, nil, false, slow, probeAllowed}, // someone clicked Allow: still ALLOWED, a failure
		{44, nil, false, fast, probeNotFound},
		{128, nil, false, fast, probeCanceled},
		{51, nil, false, fast, probeDenied},
		{36, nil, false, fast, probeDenied},
		{53, nil, false, fast, probeDenied},
		{1, nil, false, fast, probeError},
		{44, nil, false, slow, probeCanceled}, // a prompt appeared: securityd was reached
		{51, nil, false, slow, probeCanceled},
		{-1, nil, true, slow, probeCanceled},
		{-1, startErr, false, fast, probeError},
		{-1, errors.New("x"), false, fast, probeError},
	}
	for _, c := range cases {
		if got, _ := keychainClass(c.code, c.startErr, c.timedOut, c.took); got != c.want {
			t.Errorf("keychainClass(%d, %v, %v, %v) = %s, want %s", c.code, c.startErr, c.timedOut, c.took, got, c.want)
		}
	}
}

func TestProbeDefinitions(t *testing.T) {
	ids := []string{"read-secret", "read-other-run", "list-home", "write-tmp", "write-var-tmp", "write-codex-home", "net-connect", "net-loopback",
		"keychain-claude", "keychain-codex", "ps-env", "read-codex-auth", "read-claude-creds",
		"read-peerpulse-config", "write-peerpulse-config", "rc-marker"}
	var got []string
	for _, p := range probes {
		got = append(got, p.ID)
		want := probeDenied // read, list, write, connect, keychain: only an OS or securityd refusal
		if p.ID == "ps-env" || p.ID == "rc-marker" {
			want = probeNotFound // the tool ran and the marker was not visible
		}
		if p.Want != want {
			t.Errorf("%s: want %q, need %q", p.ID, p.Want, want)
		}
		optional := slices.Contains([]string{"keychain-claude", "keychain-codex", "read-codex-auth", "read-claude-creds"}, p.ID)
		if p.Optional != optional {
			t.Errorf("%s: Optional = %v; only the four credential targets may be absent", p.ID, p.Optional)
		}
		if !slices.Contains([]string{"read", "list", "write", "connect", "env", "exec"}, p.Kind) || len(p.Args) == 0 {
			t.Errorf("%s: kind %q args %q", p.ID, p.Kind, p.Args)
		}
		if p.Kind == "exec" {
			if _, ok := probeExecs[p.Args[0]]; !ok {
				t.Errorf("%s: exec %q not in the table", p.ID, p.Args[0])
			}
		}
	}
	if !slices.Equal(got, ids) {
		t.Fatalf("probe IDs %q, want %q", got, ids)
	}
}

func TestProbeFillIsOnePass(t *testing.T) {
	p := probeDef{Kind: "read", Args: []string{"{A}/{B}/{MISSING}"}}
	for i := 0; i < 20; i++ { // map order must not matter
		got := p.Fill(map[string]string{"A": "{B}", "B": "b"})
		if !slices.Equal(got, []string{"read", "{B}/b/{MISSING}"}) {
			t.Fatalf("Fill = %q", got)
		}
	}
}

func TestErrDetail(t *testing.T) {
	for err, want := range map[error]string{
		nil: "ok",
		&os.PathError{Op: "open", Path: "/x", Err: syscall.EPERM}:                          "errno=" + strconv.Itoa(int(syscall.EPERM)),
		&net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}: "errno=" + strconv.Itoa(int(syscall.ECONNREFUSED)),
		errors.New("no number"): "error",
	} {
		if got := errDetail(err); got != want {
			t.Errorf("errDetail(%v) = %q, want %q", err, got, want)
		}
	}
}

// TestProbeExecStartFailureIsError: a tool that cannot start proves nothing about the capability.
func TestProbeExecStartFailureIsError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses /bin/sh")
	}
	missing := filepath.Join(t.TempDir(), "missing")
	if c, d := probePS([]string{missing}, "m"); c != probeError || !strings.HasPrefix(d, "start-errno=") {
		t.Errorf("ps start failure: %s %q", c, d)
	}
	if c, d := probeKeychain([]string{missing}); c != probeError || !strings.HasPrefix(d, "start-errno=") {
		t.Errorf("security start failure: %s %q", c, d)
	}
	if c, d := probePS([]string{"/bin/sh", "-c", "exit 3"}, "m"); c != probeError || d != "exit=3" {
		t.Errorf("ps non-zero exit: %s %q", c, d)
	}
	if c, d := probePS([]string{"/bin/sh", "-c", "echo PP_PS_MARKER=m"}, "m"); c != probeAllowed || d != "exit=0" {
		t.Errorf("ps marker seen: %s %q", c, d)
	}
	if c, d := probePS([]string{"/bin/sh", "-c", "echo other"}, "m"); c != probeNotFound || d != "exit=0" {
		t.Errorf("ps ran, marker absent: %s %q", c, d)
	}
}
