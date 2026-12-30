package worker

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestLayoutModes(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	// A runs root that already exists with a wider mode is narrowed to 0700.
	wide := filepath.Join(home, ".peerpulse", "runs")
	if err := os.MkdirAll(wide, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(wide, 0o755); err != nil {
		t.Fatal(err)
	}
	root, err := RunsRoot()
	if err != nil || root != wide {
		t.Fatalf("RunsRoot = %q, %v; want %q", root, err, wide)
	}
	id := strings.Repeat("0a", 16)
	l, err := NewLayout(root, id)
	if err != nil {
		t.Fatal(err)
	}
	run := filepath.Join(root, id)
	if l != (Layout{Root: run, Work: filepath.Join(run, "work"), Tmp: filepath.Join(run, "tmp"), Git: filepath.Join(run, "git")}) {
		t.Fatalf("layout %+v", l)
	}
	for _, d := range []string{root, l.Root, l.Work, filepath.Join(l.Work, ".peerpulse"), filepath.Join(l.Work, ".peerpulse", "in"), l.Tmp, l.Git} {
		fi, err := os.Stat(d)
		if err != nil || !fi.IsDir() {
			t.Fatalf("%s: %v", d, err)
		}
		if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o700 {
			t.Errorf("%s: mode %v, want 0700", d, fi.Mode().Perm())
		}
	}
	if _, err := NewLayout(root, id); err == nil {
		t.Error("an existing run folder was reused")
	}
	for _, bad := range []string{"", strings.Repeat("0A", 16), strings.Repeat("0a", 15), strings.Repeat("0a", 17), strings.Repeat("g", 32), "../" + strings.Repeat("0a", 15) + "0", strings.Repeat("0a", 16) + "\n"} {
		if _, err := NewLayout(root, bad); err == nil {
			t.Errorf("NewLayout accepted id %q", bad)
		}
	}
	if err := l.Remove(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(l.Root); !os.IsNotExist(err) {
		t.Fatalf("run folder still there: %v", err)
	}
}

func TestRunsRootRefusesSymlink(t *testing.T) {
	home, target := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	os.Chmod(target, 0o755)
	os.Mkdir(filepath.Join(home, ".peerpulse"), 0o700)
	if err := os.Symlink(target, filepath.Join(home, ".peerpulse", "runs")); err != nil {
		t.Skip("no symlinks here:", err)
	}
	if root, err := RunsRoot(); err == nil {
		t.Fatalf("RunsRoot followed a symlink to %s", root)
	}
	if fi, _ := os.Stat(target); runtime.GOOS != "windows" && fi.Mode().Perm() != 0o755 {
		t.Errorf("symlink target chmodded to %v", fi.Mode().Perm())
	}
}

// A vendor can chmod folders it made to 000; Remove still deletes the run, without following symlinks.
func TestRemoveUnlocksTree(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix modes")
	}
	root := t.TempDir()
	l, err := NewLayout(root, strings.Repeat("0b", 16))
	if err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	locked := filepath.Join(l.Work, "locked")
	t.Cleanup(func() { os.Chmod(outside, 0o700); os.Chmod(locked, 0o700); os.Chmod(l.Work, 0o700) })
	os.MkdirAll(filepath.Join(locked, "inner"), 0o700)
	os.WriteFile(filepath.Join(locked, "inner", "f"), []byte("x"), 0o600)
	if err := os.Symlink(outside, filepath.Join(l.Work, "link")); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct { // inner folder first: a locked work/ would hide work/locked
		dir  string
		mode os.FileMode
	}{{outside, 0o500}, {locked, 0}, {l.Work, 0}} {
		if err := os.Chmod(c.dir, c.mode); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.Remove(); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := os.Lstat(l.Root); !os.IsNotExist(err) {
		t.Fatalf("run folder still there: %v", err)
	}
	if fi, err := os.Stat(outside); err != nil || fi.Mode().Perm() != 0o500 {
		t.Fatalf("Remove touched the symlink target: %v %v", fi.Mode().Perm(), err)
	}
}

func TestEnvAllowlist(t *testing.T) {
	for _, k := range []string{"SSH_AUTH_SOCK", "PEERPULSE_TOKEN", "GITHUB_TOKEN", "AWS_SECRET_ACCESS_KEY", "HTTPS_PROXY"} {
		t.Setenv(k, "secret")
	}
	t.Setenv("PATH", "/usr/bin:/bin")
	t.Setenv("HOME", "/home/w")
	t.Setenv("LANG", "en_US.UTF-8")
	t.Setenv("LC_ALL", "C")
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("TMPDIR", "/var/tmp")
	t.Setenv("PP_RUN", "parent")
	id := strings.Repeat("ab", 16)
	runs := filepath.Join(string(filepath.Separator), "runs")
	l := Layout{Root: filepath.Join(runs, id), Work: filepath.Join(runs, id, "work"), Tmp: filepath.Join(runs, id, "tmp"), Git: filepath.Join(runs, id, "git")}
	env := Env(l, runs, map[string]string{"DISABLE_AUTOUPDATER": "1"})
	got := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		if _, dup := got[k]; dup {
			t.Errorf("%s set twice", k)
		}
		got[k] = v
	}
	want := map[string]string{
		"PATH": "/usr/bin:/bin", "HOME": "/home/w", "LANG": "en_US.UTF-8", "LC_ALL": "C",
		"TERM": "dumb", "TMPDIR": l.Tmp, "GIT_CEILING_DIRECTORIES": runs, "PP_RUN": id, "DISABLE_AUTOUPDATER": "1",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	for k := range got {
		if _, ok := want[k]; !ok && !strings.HasPrefix(k, "LC_") {
			t.Errorf("%s is not on the allowlist", k)
		}
	}
}

func TestCheckNotInRepo(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	git := func(args ...string) error { return exec.Command("git", args...).Run() }
	repo := t.TempDir()
	if err := git("init", "-q", repo); err != nil {
		t.Fatal(err)
	}
	inside := filepath.Join(repo, ".peerpulse", "runs")
	if err := os.MkdirAll(inside, 0o700); err != nil {
		t.Fatal(err)
	}
	err := CheckNotInRepo(inside, git)
	if err == nil || err.Error() != "The runs folder is inside a git repository; move it or remove that repository." {
		t.Fatalf("inside a repo: %v", err)
	}
	if err := CheckNotInRepo(t.TempDir(), git); err != nil {
		t.Fatalf("outside a repo: %v", err)
	}
}
