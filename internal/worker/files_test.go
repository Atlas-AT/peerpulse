package worker

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"

	p "github.com/atlas-at/peerpulse/internal/protocol"
)

func newWork(t *testing.T) Layout {
	t.Helper()
	l, err := NewLayout(t.TempDir(), "0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a")
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func put(t *testing.T, l Layout, rel, body string) {
	t.Helper()
	full := filepath.Join(l.Work, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func wantOutputs(t *testing.T, l Layout, expected []string, max int64) {
	t.Helper()
	if _, err := Collect(l, expected, max); !errors.Is(err, ErrOutputs) {
		t.Fatalf("err = %v, want ErrOutputs", err)
	}
}

func TestCollectExact(t *testing.T) {
	l := newWork(t)
	put(t, l, "b.txt", "bee")
	put(t, l, "a/a.txt", "ay")
	put(t, l, ".peerpulse/task.json", "ignored")
	exp := []string{"b.txt", "a/a.txt"}
	got, err := Collect(l, exp, 100)
	if err != nil || len(got) != 2 {
		t.Fatalf("Collect = %v, %v", got, err)
	}
	sum := sha256.Sum256([]byte("bee"))
	if got[0].Path != "b.txt" || got[0].Size != 3 || got[0].SHA256 != hex.EncodeToString(sum[:]) || string(got[0].Data) != "bee" || got[1].Path != "a/a.txt" {
		t.Fatalf("bad files %+v", got)
	}
	// total size cap
	wantOutputs(t, l, exp, 4)
	// missing
	wantOutputs(t, l, append(exp, "c.txt"), 100)
	// extra
	put(t, l, "extra.txt", "x")
	wantOutputs(t, l, exp, 100)
	os.Remove(filepath.Join(l.Work, "extra.txt"))
	// a nested .peerpulse is an ordinary path
	put(t, l, "x/.peerpulse/y", "x")
	wantOutputs(t, l, exp, 100)
}

func TestCollectLinksAndDirs(t *testing.T) {
	l := newWork(t)
	outside := filepath.Join(t.TempDir(), "o.txt")
	os.WriteFile(outside, []byte("o"), 0o600)
	if err := os.Symlink(outside, filepath.Join(l.Work, "s.txt")); err != nil {
		t.Skip("no symlinks")
	}
	wantOutputs(t, l, []string{"s.txt"}, 100)
	os.Remove(filepath.Join(l.Work, "s.txt"))

	// symlink pointing inside work is still a violation
	put(t, l, "real.txt", "r")
	os.Symlink("real.txt", filepath.Join(l.Work, "inner.txt"))
	wantOutputs(t, l, []string{"real.txt"}, 100)
	os.Remove(filepath.Join(l.Work, "inner.txt"))

	// a symlink at .peerpulse is not ignored
	os.RemoveAll(filepath.Join(l.Work, ".peerpulse"))
	os.Symlink(t.TempDir(), filepath.Join(l.Work, ".peerpulse"))
	wantOutputs(t, l, []string{"real.txt"}, 100)
	os.Remove(filepath.Join(l.Work, ".peerpulse"))

	// directory named like an expected file
	os.Mkdir(filepath.Join(l.Work, "d.txt"), 0o700)
	wantOutputs(t, l, []string{"real.txt", "d.txt"}, 100)
}

func TestCollectHardLink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("nlink not checked on windows")
	}
	l := newWork(t)
	outside := filepath.Join(t.TempDir(), "o.txt")
	os.WriteFile(outside, []byte("o"), 0o600)
	if err := os.Link(outside, filepath.Join(l.Work, "h.txt")); err != nil {
		t.Skip("no hard links")
	}
	wantOutputs(t, l, []string{"h.txt"}, 100)
}

func TestCollectParentSwap(t *testing.T) {
	l := newWork(t)
	other := t.TempDir()
	os.WriteFile(filepath.Join(other, "b.txt"), []byte("b"), 0o600)
	if err := os.Symlink(other, filepath.Join(l.Work, "a")); err != nil {
		t.Skip("no symlinks")
	}
	wantOutputs(t, l, []string{"a/b.txt"}, 100)
}

func TestWriteTaskStaysInside(t *testing.T) {
	l := newWork(t)
	in := []p.File{{Path: "sub/x.txt", Data: []byte("hi")}}
	if err := WriteTask(l, map[string]any{"k": "v"}, in); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(l.Work, ".peerpulse", "in", "sub", "x.txt"))
	if err != nil || string(b) != "hi" {
		t.Fatalf("%q %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(l.Work, ".peerpulse", "task.json")); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		for rel, want := range map[string]os.FileMode{".peerpulse/in/sub": 0o700, ".peerpulse/in/sub/x.txt": 0o600, ".peerpulse/task.json": 0o600} {
			fi, _ := os.Stat(filepath.Join(l.Work, filepath.FromSlash(rel)))
			if fi == nil || fi.Mode().Perm() != want {
				t.Fatalf("%s mode %v want %v", rel, fi, want)
			}
		}
	}
	// existing input is an error
	if err := WriteTask(l, map[string]any{}, in); err == nil {
		t.Fatal("rewrote an existing input")
	}
	// escapes are refused and write nothing outside in/
	for _, bad := range []string{"../../../escape", "../../escape", "../x", "/abs", "a/../../../../escape"} {
		l2 := newWork2(t)
		if err := WriteTask(l2, map[string]any{}, []p.File{{Path: bad, Data: []byte("x")}}); err == nil {
			t.Fatalf("%q accepted", bad)
		}
		if _, err := os.Stat(filepath.Join(l2.Work, "escape")); err == nil {
			t.Fatalf("%q wrote into work/", bad)
		}
		if _, err := os.Stat(filepath.Join(l2.Root, "escape")); err == nil {
			t.Fatalf("%q wrote into run/", bad)
		}
	}
	// a symlinked input folder is not followed
	l3 := newWork2(t)
	out := t.TempDir()
	if err := os.Symlink(out, filepath.Join(l3.Work, ".peerpulse", "in", "ln")); err == nil {
		if err := WriteTask(l3, map[string]any{}, []p.File{{Path: "ln/x", Data: []byte("x")}}); err == nil {
			t.Fatal("followed symlink")
		}
		if _, err := os.Stat(filepath.Join(out, "x")); err == nil {
			t.Fatal("wrote through symlink")
		}
	}
}

func newWork2(t *testing.T) Layout {
	t.Helper()
	l, err := NewLayout(t.TempDir(), "1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b")
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestCollectOnlyTowardExpected(t *testing.T) {
	l := newWork(t)
	put(t, l, "a/b/c.txt", "c")
	if got, err := Collect(l, []string{"a/b/c.txt"}, 10); err != nil || len(got) != 1 {
		t.Fatalf("%v %v", got, err)
	}
	// empty folder anywhere, extra sibling folder, extra file in a prefix folder
	for _, rel := range []string{"empty", "a/empty", "a/b/empty"} {
		if err := os.Mkdir(filepath.Join(l.Work, filepath.FromSlash(rel)), 0o700); err != nil {
			t.Fatal(err)
		}
		wantOutputs(t, l, []string{"a/b/c.txt"}, 10)
		os.Remove(filepath.Join(l.Work, filepath.FromSlash(rel)))
	}
	put(t, l, "a/x.txt", "x")
	wantOutputs(t, l, []string{"a/b/c.txt"}, 10)
}

func TestCollectBounded(t *testing.T) {
	l := newWork(t)
	put(t, l, "x.txt", "x")
	big := filepath.Join(l.Work, "many")
	if err := os.Mkdir(big, 0o700); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10000; i++ {
		f, err := os.Create(filepath.Join(big, "f"+strconv.Itoa(i)))
		if err != nil {
			t.Fatal(err)
		}
		f.Close()
	}
	start := time.Now()
	wantOutputs(t, l, []string{"x.txt"}, 10)
	if d := time.Since(start); d > time.Second {
		t.Fatalf("took %v", d)
	}
	// a deep chain of folders that is not expected stops at its first folder
	l2 := newWork2(t)
	put(t, l2, "x.txt", "x")
	rel := ""
	for i := 0; i < 300; i++ {
		rel = filepath.Join(rel, "d")
	}
	if err := os.MkdirAll(filepath.Join(l2.Work, rel), 0o700); err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	wantOutputs(t, l2, []string{"x.txt"}, 10)
	if d := time.Since(start); d > time.Second {
		t.Fatalf("took %v", d)
	}
}

func TestCollectDuplicatesAndCount(t *testing.T) {
	l := newWork(t)
	put(t, l, "a.txt", "a")
	wantOutputs(t, l, []string{"a.txt", "a.txt"}, 10)
	many := []string{"a.txt"}
	for i := 0; i < p.MaxFiles; i++ {
		many = append(many, "m"+strconv.Itoa(i))
	}
	wantOutputs(t, l, many, 10)
}

func TestCollectWorkIsLink(t *testing.T) {
	l := newWork(t)
	target := t.TempDir()
	os.WriteFile(filepath.Join(target, "KEY"), []byte("secret"), 0o600)
	os.RemoveAll(l.Work)
	if err := os.Symlink(target, l.Work); err != nil {
		t.Skip("no symlinks")
	}
	wantOutputs(t, l, []string{"KEY"}, 100)
	// work/ gone entirely is also ErrOutputs
	os.Remove(l.Work)
	wantOutputs(t, l, []string{"KEY"}, 100)
}

func TestCollectNonLocalExpected(t *testing.T) {
	l := newWork(t)
	for _, e := range []string{"/abs", "../x", "a/../../x", ""} {
		wantOutputs(t, l, []string{e}, 10)
	}
}

func TestCollectBatchesPrefixFolder(t *testing.T) {
	l := newWork(t)
	put(t, l, "many/x.txt", "x")
	for i := 0; i < 20000; i++ {
		f, err := os.Create(filepath.Join(l.Work, "many", "f"+strconv.Itoa(i)))
		if err != nil {
			t.Fatal(err)
		}
		f.Close()
	}
	var m0, m1 runtime.MemStats
	runtime.ReadMemStats(&m0)
	start := time.Now()
	wantOutputs(t, l, []string{"many/x.txt"}, 10)
	runtime.ReadMemStats(&m1)
	if d := time.Since(start); d > time.Second {
		t.Fatalf("took %v", d)
	}
	if got := m1.TotalAlloc - m0.TotalAlloc; got > 512<<10 {
		t.Fatalf("allocated %d bytes listing a flooded folder", got)
	}
}
