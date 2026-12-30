//go:build !windows

package worker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	p "github.com/atlas-at/peerpulse/internal/protocol"
)

// fixtureGit runs plain git to build fixtures only; anything that inspects a repo uses hardenedGit.
// No auto maintenance: a commit's detached `git maintenance run` would change .git while a test
// checks that PeerPulse left the owner repo untouched.
func fixtureGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=T", "-c", "user.email=t@example.invalid", "-c", "init.defaultBranch=main",
		"-c", "maintenance.auto=false"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func hgit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := hardenedGit(context.Background(), dir, args...).Output()
	if err != nil {
		t.Fatalf("hardened git %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

// ownerRepo commits files (a value starting "->" is a symlink target) and returns the repo.
func ownerRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	repo := t.TempDir()
	fixtureGit(t, repo, "init", "-q")
	for name, body := range files {
		full := filepath.Join(repo, name)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		var err error
		if target, ok := strings.CutPrefix(body, "->"); ok {
			err = os.Symlink(target, full)
		} else {
			err = os.WriteFile(full, []byte(body), 0o644)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	fixtureGit(t, repo, "add", "-A", "--force") // committed even when a .gitignore matches
	fixtureGit(t, repo, "commit", "-q", "--allow-empty", "-m", "init")
	return repo
}

// hashTree records every entry under dir, .git included: mode, then content or link target.
func hashTree(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := os.Lstat(path)
		if err != nil {
			return err
		}
		v := fi.Mode().String()
		switch {
		case fi.Mode()&fs.ModeSymlink != 0:
			target, _ := os.Readlink(path)
			v += " -> " + target
		case fi.Mode().IsRegular():
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(b)
			v += " " + hex.EncodeToString(sum[:]) + " " + fi.ModTime().String()
		}
		out[path] = v
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func sameTree(t *testing.T, before, after map[string]string) {
	t.Helper()
	for k, v := range before {
		if after[k] != v {
			t.Errorf("owner repo changed at %s: %q -> %q", k, v, after[k])
		}
	}
	for k := range after {
		if _, ok := before[k]; !ok {
			t.Errorf("owner repo gained %s", k)
		}
	}
}

func newTestLayout(t *testing.T) Layout {
	t.Helper()
	l, err := NewLayout(t.TempDir(), newRunID())
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// markerScript writes an executable script that creates marker when run.
func markerScript(t *testing.T) (script, marker string) {
	t.Helper()
	dir := t.TempDir()
	marker = filepath.Join(dir, "ran")
	script = filepath.Join(dir, "hook.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return script, marker
}

const dashName, nlName = "-dash.txt", "new\nline.txt"

func TestSnapshotPatchRoundTrip(t *testing.T) {
	repo := ownerRepo(t, map[string]string{
		"a.txt": "a\n", "del.txt": "bye\n", "bin.dat": "\x00\x01\x02bin", "sub/link": "->../a.txt",
		dashName: "dash\n", nlName: "nl\n",
	})
	head := hgit(t, repo, "rev-parse", "HEAD")
	// Owner config that would run something if git honoured it, and a hook.
	script, marker := markerScript(t)
	fixtureGit(t, repo, "config", "core.fsmonitor", script)
	fixtureGit(t, repo, "config", "core.hooksPath", filepath.Dir(script))
	before := hashTree(t, repo)

	h := newHarness(t, strings.Join([]string{
		"test -f .peerpulse/task.json || exit 4",
		"test -L sub/link || exit 5",
		"echo new > added.txt",
		"rm del.txt",
		`printf '\003\002\001\000changed' > bin.dat`,
		"echo more >> ./" + dashName,
		`echo more >> "$(printf 'new\nline.txt')"`,
	}, "\n"))
	h.cfg.Repo = repo
	h.start()
	task := map[string]any{"task_id": "t1", "scope": "Edit.", "allowed": []any{"Edit."},
		"not_allowed": []any{"Anything else."}, "expected_files": []any{"change.patch"}}
	rid := h.call(h.alice, "/v1/tasks", map[string]any{"to": "laptop-claude", "task": task, "files": []any{}})["id"].(string)
	m := h.waitState(h.alice, rid, "answered", 20*time.Second)
	if want := noteDone + " HEAD " + head; note(m) != want {
		t.Fatalf("note = %q, want %q", note(m), want)
	}
	files, err := p.CheckFiles(h.call(h.alice, "/v1/tasks/"+rid+"/result", nil)["files"])
	if err != nil || len(files) != 1 || files[0].Path != "change.patch" {
		t.Fatalf("files = %v %v", files, err)
	}
	h.waitRunsEmpty(5 * time.Second)
	sameTree(t, before, hashTree(t, repo))
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the owner repo's fsmonitor or hook ran")
	}
	if bytes.Contains(files[0].Data, []byte(".peerpulse")) {
		t.Fatalf("patch touches .peerpulse:\n%s", files[0].Data)
	}

	clone := filepath.Join(t.TempDir(), "clone")
	fixtureGit(t, t.TempDir(), "-c", "core.hooksPath=/dev/null", "clone", "-q", "--no-hardlinks", repo, clone)
	patch := filepath.Join(t.TempDir(), "change.patch")
	os.WriteFile(patch, files[0].Data, 0o600)
	hgit(t, clone, "apply", "--check", patch)
	hgit(t, clone, "apply", patch)
	for name, want := range map[string]string{"added.txt": "new\n", "bin.dat": "\x03\x02\x01\x00changed",
		dashName: "dash\nmore\n", nlName: "nl\nmore\n", "a.txt": "a\n"} {
		if got, _ := os.ReadFile(filepath.Join(clone, name)); string(got) != want {
			t.Errorf("%q = %q, want %q", name, got, want)
		}
	}
	if _, err := os.Stat(filepath.Join(clone, "del.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("del.txt not deleted: %v", err)
	}
}

func TestRepoWorkerNeedsOnePatchFile(t *testing.T) {
	h := newHarness(t, "echo x > out.txt")
	h.cfg.Repo = ownerRepo(t, map[string]string{"a.txt": "a\n"})
	h.start()
	rid := h.send(h.alice, "t1") // expects out.txt
	if m := h.waitState(h.alice, rid, "failed", 15*time.Second); note(m) != noteOutputs {
		t.Fatalf("note = %v", note(m))
	}
	if h.fake.argvCalls.Load() != 0 {
		t.Fatal("the vendor ran")
	}
}

func TestRepoSnapshotRefusalFailsTheTask(t *testing.T) {
	h := newHarness(t, "echo x > out.patch")
	h.cfg.Repo = ownerRepo(t, map[string]string{"link": "->/"})
	h.start()
	task := map[string]any{"task_id": "t1", "scope": "Edit.", "allowed": []any{"Edit."},
		"not_allowed": []any{"Anything else."}, "expected_files": []any{"out.patch"}}
	rid := h.call(h.alice, "/v1/tasks", map[string]any{"to": "laptop-claude", "task": task, "files": []any{}})["id"].(string)
	if m := h.waitState(h.alice, rid, "failed", 15*time.Second); note(m) != noteSnapLink {
		t.Fatalf("note = %v", note(m))
	}
	if h.fake.argvCalls.Load() != 0 {
		t.Fatal("the vendor ran")
	}
	h.waitRunsEmpty(5 * time.Second)
}

func TestSnapshotRefusesOutwardSymlink(t *testing.T) {
	for _, c := range []struct {
		name  string
		files map[string]string
	}{
		{"root", map[string]string{"link": "->/"}},
		{"absolute", map[string]string{"link": "->/etc/passwd"}},
		{"parent", map[string]string{"link": "->../x"}},
		{"deep-parent", map[string]string{"a/link": "->../../x"}},
		{"through-link", map[string]string{"d": "->.", "e": "->d/.."}},
		{"inner-dotdot", map[string]string{"a/link": "->b/../../.."}},
	} {
		t.Run(c.name, func(t *testing.T) {
			repo := ownerRepo(t, c.files)
			before := hashTree(t, repo)
			if _, err := Snapshot(context.Background(), repo, newTestLayout(t), 1<<20); !errors.Is(err, ErrSnapshot) {
				t.Fatalf("err = %v", err)
			}
			sameTree(t, before, hashTree(t, repo))
		})
	}
	// Links that stay inside are kept.
	repo := ownerRepo(t, map[string]string{"a/b/x": "x", "a/link": "->b/x", "a/b/up": "->../../a/b/x", "self": "->."})
	l := newTestLayout(t)
	if _, err := Snapshot(context.Background(), repo, l, 1<<20); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(l.Work, "a/link")); string(got) != "x" {
		t.Fatalf("a/link = %q", got)
	}
}

func TestSnapshotRefusesGitlinkAndLFS(t *testing.T) {
	t.Run("gitlink", func(t *testing.T) {
		repo := ownerRepo(t, map[string]string{"a.txt": "a\n"})
		head := hgit(t, repo, "rev-parse", "HEAD")
		fixtureGit(t, repo, "update-index", "--add", "--cacheinfo", "160000,"+head+",sub")
		fixtureGit(t, repo, "commit", "-q", "-m", "sub")
		if _, err := Snapshot(context.Background(), repo, newTestLayout(t), 1<<20); !errors.Is(err, ErrSnapshot) {
			t.Fatalf("err = %v", err)
		}
	})
	for name, attrs := range map[string]string{"lfs": "*.bin filter=lfs diff=lfs merge=lfs -text\n",
		"any-filter": "*.bin filter=crypt\n", "export-subst": "*.bin export-subst\n"} {
		t.Run(name, func(t *testing.T) {
			repo := ownerRepo(t, map[string]string{".gitattributes": attrs, "x.bin": "$Format:%H$\n"})
			script, marker := markerScript(t)
			fixtureGit(t, repo, "config", "filter.lfs.smudge", script)
			fixtureGit(t, repo, "config", "filter.crypt.smudge", script)
			before := hashTree(t, repo)
			if _, err := Snapshot(context.Background(), repo, newTestLayout(t), 1<<20); !errors.Is(err, ErrSnapshot) {
				t.Fatalf("err = %v", err)
			}
			if _, err := os.Stat(marker); err == nil {
				t.Fatal("a smudge filter ran")
			}
			sameTree(t, before, hashTree(t, repo))
		})
	}
}

func TestSnapshotSizeCap(t *testing.T) {
	if maxSnapshot != 500<<20 || maxWorkBytes != 500<<20 { // the spec's cap
		t.Fatalf("snapshot cap = %d, work cap = %d, want 500 MiB", maxSnapshot, maxWorkBytes)
	}
	repo := ownerRepo(t, map[string]string{"a": strings.Repeat("x", 600), "b": strings.Repeat("y", 400)})
	if _, err := Snapshot(context.Background(), repo, newTestLayout(t), 999); !errors.Is(err, ErrSnapshot) {
		t.Fatalf("err = %v", err)
	}
	if _, err := Snapshot(context.Background(), repo, newTestLayout(t), 1000); err != nil {
		t.Fatal(err)
	}
}

func TestSnapshotSkipsVendorInstructions(t *testing.T) {
	repo := ownerRepo(t, map[string]string{
		"keep.txt": "k", "CLAUDE.md": "x", "CLAUDE.local.md": "x", "AGENTS.md": "x", "docs/AGENTS.override.md": "x",
		"docs/claude.md": "x", ".claude/settings.json": "{}", "sub/.codex/config.toml": "x", ".peerpulse/task.json": "{}",
		".mcp.json": "{}", "sub/.MCP.json": "{}", ".agents/skills/s/SKILL.md": "x", "sub/.Agents/x": "x",
		"docs/keep.md": "k",
	})
	l := newTestLayout(t)
	head, err := Snapshot(context.Background(), repo, l, 1<<20)
	if err != nil || head != hgit(t, repo, "rev-parse", "HEAD") {
		t.Fatalf("head %q err %v", head, err)
	}
	var got []string
	filepath.WalkDir(l.Work, func(path string, d fs.DirEntry, err error) error {
		if !d.IsDir() {
			rel, _ := filepath.Rel(l.Work, path)
			got = append(got, rel)
		}
		return nil
	})
	if want := []string{"docs/keep.md", "keep.txt"}; !slices.Equal(got, want) {
		t.Fatalf("work holds %v, want %v", got, want)
	}
}

// snapshotAndBaseline gives a ready run over a small owner repo.
func snapshotAndBaseline(t *testing.T, files map[string]string) Layout {
	t.Helper()
	l := newTestLayout(t)
	if _, err := Snapshot(context.Background(), ownerRepo(t, files), l, 1<<20); err != nil {
		t.Fatal(err)
	}
	if err := Baseline(context.Background(), l); err != nil {
		t.Fatal(err)
	}
	return l
}

// git commit starts a detached `git maintenance run --auto` that outlives it. Baseline's commit must
// not: that process would keep writing in a run folder the worker no longer controls.
func TestBaselineStartsNoBackgroundMaintenance(t *testing.T) {
	l := newTestLayout(t)
	write(t, filepath.Join(l.Git, "config"), "[gc]\n\tauto = 1\n\tautoDetach = true\n", 0o600) // gc at the first loose object
	for i := range 600 {
		write(t, filepath.Join(l.Work, "f"+strconv.Itoa(i)), strconv.Itoa(i), 0o600)
	}
	if err := Baseline(context.Background(), l); err != nil {
		t.Fatal(err)
	}
	before := hashTree(t, l.Git)
	time.Sleep(3 * time.Second) // a detached gc packs the loose objects within this
	sameTree(t, before, hashTree(t, l.Git))
}

func write(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

func TestModelWrittenGitConfigNeverRuns(t *testing.T) {
	l := snapshotAndBaseline(t, map[string]string{"a.txt": "a\n"})
	script, marker := markerScript(t)
	// What a model might plant: its own .git with an fsmonitor and a filter driver, and attributes using it.
	write(t, filepath.Join(l.Work, ".git/config"), "[core]\n\tfsmonitor = "+script+"\n[filter \"evil\"]\n\tclean = "+script+"\n\tsmudge = "+script+"\n[diff \"evil\"]\n\ttextconv = "+script+"\n", 0o600)
	write(t, filepath.Join(l.Work, ".git/HEAD"), "ref: refs/heads/main\n", 0o600)
	write(t, filepath.Join(l.Work, ".gitattributes"), "* filter=evil diff=evil\n", 0o600)
	write(t, filepath.Join(l.Work, "a.txt"), "changed\n", 0o600)
	patch, _, err := Patch(context.Background(), l)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("model-written git config ran")
	}
	if bytes.Contains(patch, []byte(".git/")) || !bytes.Contains(patch, []byte("+changed")) {
		t.Fatalf("patch:\n%s", patch)
	}
}

func TestPlantedGitDirIgnored(t *testing.T) {
	l := snapshotAndBaseline(t, map[string]string{"a.txt": "a\n"})
	// A whole repository planted in work/ whose HEAD says a.txt is something else.
	other := ownerRepo(t, map[string]string{"a.txt": "planted\n"})
	if err := os.CopyFS(filepath.Join(l.Work, ".git"), os.DirFS(filepath.Join(other, ".git"))); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(l.Work, "b.txt"), "b\n", 0o600)
	patch, _, err := Patch(context.Background(), l)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(patch, []byte("a.txt")) || bytes.Contains(patch, []byte(".git")) || !bytes.Contains(patch, []byte("+b")) {
		t.Fatalf("patch:\n%s", patch)
	}
}

func TestPatchRefusesHardLinkAndLinkedWork(t *testing.T) {
	l := snapshotAndBaseline(t, map[string]string{"a.txt": "a\n"})
	secret := filepath.Join(t.TempDir(), "secret")
	write(t, secret, "s3cret\n", 0o600)
	if err := os.Link(secret, filepath.Join(l.Work, "x")); err != nil {
		t.Fatal(err)
	}
	if patch, _, err := Patch(context.Background(), l); err == nil || bytes.Contains(patch, []byte("s3cret")) {
		t.Fatalf("hard link: err %v patch %s", err, patch)
	}
	os.Remove(filepath.Join(l.Work, "x"))
	if _, _, err := Patch(context.Background(), l); err != nil {
		t.Fatal(err)
	}
	// work/ itself swapped for a link elsewhere.
	os.Rename(l.Work, l.Work+".old")
	os.Symlink(filepath.Dir(secret), l.Work)
	if _, _, err := Patch(context.Background(), l); err == nil {
		t.Fatal("a linked work folder was diffed")
	}
}

func TestRiskyFilesListed(t *testing.T) {
	l := snapshotAndBaseline(t, map[string]string{"a.txt": "a\n", "run.sh": "echo\n", ".github/old.yml": "x"})
	os.Symlink("a.txt", filepath.Join(l.Work, "link"))
	os.Chmod(filepath.Join(l.Work, "run.sh"), 0o700)
	write(t, filepath.Join(l.Work, "new.sh"), "echo\n", 0o700)
	write(t, filepath.Join(l.Work, ".github/workflows/ci.yml"), "x", 0o600)
	os.Remove(filepath.Join(l.Work, ".github/old.yml"))
	write(t, filepath.Join(l.Work, ".husky/pre-commit"), "x", 0o600)
	write(t, filepath.Join(l.Work, ".pre-commit-config.yaml"), "x", 0o600)
	write(t, filepath.Join(l.Work, "sub/.pre-commit-config.yaml"), "x", 0o600)
	write(t, filepath.Join(l.Work, "ok.txt"), "x", 0o600)
	write(t, filepath.Join(l.Work, "a.txt"), "b\n", 0o600)
	_, risky, err := Patch(context.Background(), l)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(risky)
	want := []string{".github/old.yml", ".github/workflows/ci.yml", ".husky/pre-commit", ".pre-commit-config.yaml",
		"link", "new.sh", "run.sh", "sub/.pre-commit-config.yaml"}
	if !slices.Equal(risky, want) {
		t.Fatalf("risky = %q, want %q", risky, want)
	}
}

func TestRiskyNoteBounded(t *testing.T) {
	var risky []string
	for range 500 {
		risky = append(risky, ".github/"+strings.Repeat("x", 40))
	}
	risky = append(risky, "a\nb")
	n := repoNote("abc", risky)
	if len([]rune(n)) > 4000 || !strings.HasPrefix(n, noteDone+" HEAD abc Review before applying: ") || !strings.HasSuffix(n, " more.") {
		t.Fatalf("note = %q", n)
	}
	if n := repoNote("abc", []string{"a\nb", "c"}); n != noteDone+` HEAD abc Review before applying: "a\nb", c` {
		t.Fatalf("note = %q", n)
	}
}

func TestHardenedGit(t *testing.T) {
	cmd := hardenedGit(context.Background(), "/x", "status")
	if !filepath.IsAbs(cmd.Path) || cmd.Dir != "/x" {
		t.Fatalf("path %q dir %q", cmd.Path, cmd.Dir)
	}
	if want := []string{"-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null", "-c", "protocol.allow=never",
		"-c", "core.attributesFile=/dev/null", "-c", "maintenance.auto=false"}; !slices.Equal(cmd.Args[1:11], want) {
		t.Fatalf("args = %q", cmd.Args)
	}
	for _, kv := range cmd.Env {
		k, _, _ := strings.Cut(kv, "=")
		if !slices.Contains([]string{"PATH", "HOME", "GIT_CONFIG_NOSYSTEM", "GIT_CONFIG_GLOBAL", "GIT_ATTR_NOSYSTEM"}, k) {
			t.Fatalf("env has %q", kv)
		}
	}
	if !slices.Contains(cmd.Env, "GIT_CONFIG_NOSYSTEM=1") || !slices.Contains(cmd.Env, "GIT_CONFIG_GLOBAL=/dev/null") {
		t.Fatalf("env = %q", cmd.Env)
	}
}

// fixtureGitIn is fixtureGit with stdin.
func fixtureGitIn(t *testing.T, dir, stdin string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(stdin)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// treeEntry is one entry of a raw tree: a value "->x" is a symlink, a map a subtree, a string a file.
func mkTree(t *testing.T, repo string, entries map[string]any) string {
	t.Helper()
	var lines []string
	for name, v := range entries {
		switch v := v.(type) {
		case map[string]any:
			lines = append(lines, "040000 tree "+mkTree(t, repo, v)+"\t"+name)
		case string:
			mode, body := "100644", v
			if target, ok := strings.CutPrefix(v, "->"); ok {
				mode, body = "120000", target
			}
			lines = append(lines, mode+" blob "+fixtureGitIn(t, repo, body, "hash-object", "-w", "--stdin")+"\t"+name)
		}
	}
	return fixtureGitIn(t, repo, strings.Join(lines, "\n")+"\n", "mktree")
}

// rawRepo commits a tree git's index could not hold on this disk (names differing only in case, a
// link and a folder of one name), built with mktree.
func rawRepo(t *testing.T, entries map[string]any) string {
	t.Helper()
	repo := t.TempDir()
	fixtureGit(t, repo, "init", "-q")
	c := fixtureGit(t, repo, "commit-tree", "-m", "x", mkTree(t, repo, entries))
	fixtureGit(t, repo, "update-ref", "refs/heads/main", c)
	return repo
}

func TestSnapshotRefusesAliasedParents(t *testing.T) {
	for name, entries := range map[string]map[string]any{
		"case-alias":     {"P": "->.", "p": map[string]any{"q": map[string]any{"l": "->../.."}}},
		"same-name-link": nil, // a link "d" and a tree "d": built by hand below
		"case-collision": {"A.txt": "a", "a.txt": "b"},
		"nfc-nfd":        {"é.txt": "a", "é.txt": "b"},
		"dir-case":       {"Dir": map[string]any{"x": "a"}, "dir": map[string]any{"y": "b"}},
	} {
		t.Run(name, func(t *testing.T) {
			var repo string
			if name == "same-name-link" {
				repo = t.TempDir()
				fixtureGit(t, repo, "init", "-q")
				link := fixtureGitIn(t, repo, ".", "hash-object", "-w", "--stdin")
				q := mkTree(t, repo, map[string]any{"q": map[string]any{"l": "->../.."}})
				root := fixtureGitIn(t, repo, "120000 blob "+link+"\td\n040000 tree "+q+"\td\n", "mktree")
				fixtureGit(t, repo, "update-ref", "refs/heads/main", fixtureGit(t, repo, "commit-tree", "-m", "x", root))
			} else {
				repo = rawRepo(t, entries)
			}
			l := newTestLayout(t)
			_, err := Snapshot(context.Background(), repo, l, 1<<20)
			if !errors.Is(err, ErrSnapshot) {
				t.Fatalf("err = %v", err)
			}
			// Whatever was extracted before the refusal resolves inside work/.
			filepath.WalkDir(l.Work, func(path string, d fs.DirEntry, err error) error {
				if err == nil && d.Type()&fs.ModeSymlink != 0 {
					real, rerr := filepath.EvalSymlinks(path)
					work, _ := filepath.EvalSymlinks(l.Work)
					if rerr == nil && !strings.HasPrefix(real+"/", work+"/") {
						t.Errorf("%s resolves to %s, outside work/", path, real)
					}
				}
				return nil
			})
		})
	}
}

func TestSnapshotRefusalReasons(t *testing.T) {
	for _, c := range []struct {
		repo string
		want error
	}{
		{ownerRepo(t, map[string]string{"link": "->/"}), errSnapLink},
		{ownerRepo(t, map[string]string{".gitattributes": "* filter=x\n", "a": "a"}), errSnapFilter},
		{ownerRepo(t, map[string]string{"a": strings.Repeat("x", 100)}), errSnapSize},
	} {
		if _, err := Snapshot(context.Background(), c.repo, newTestLayout(t), 50); !errors.Is(err, c.want) || !errors.Is(err, ErrSnapshot) {
			t.Errorf("err = %v, want %v", err, c.want)
		}
	}
	repo := ownerRepo(t, map[string]string{"a.txt": "a\n"})
	head := hgit(t, repo, "rev-parse", "HEAD")
	fixtureGit(t, repo, "update-index", "--add", "--cacheinfo", "160000,"+head+",sub")
	fixtureGit(t, repo, "commit", "-q", "-m", "sub")
	if _, err := Snapshot(context.Background(), repo, newTestLayout(t), 1<<20); !errors.Is(err, errSnapGitlink) {
		t.Errorf("gitlink err = %v", err)
	}
	for v, ok := range map[string]bool{"git version 2.40.0": true, "git version 2.50.1 (Apple Git-155)": true,
		"git version 2.39.5": false, "git version 1.99.0": false, "nonsense": false, "git version 3.0.0": true} {
		if gitVersionOK(v) != ok {
			t.Errorf("gitVersionOK(%q) = %v", v, !ok)
		}
	}
	for err, n := range map[error]string{errSnapLink: noteSnapLink, errSnapGitlink: noteSnapGitlink, errSnapFilter: noteSnapFilter,
		errSnapSize: noteSnapSize, errSnapGitVersion: noteSnapGitVersion, ErrSnapshot: noteSnapshot} {
		if snapshotNote(err) != n {
			t.Errorf("snapshotNote(%v) = %q", err, snapshotNote(err))
		}
	}
}

func TestSnapshotHonoursDeadline(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Snapshot(ctx, ownerRepo(t, map[string]string{"a": "a"}), newTestLayout(t), 1<<20); !errors.Is(err, ErrSnapshot) {
		t.Fatalf("err = %v", err)
	}
}

func TestIgnoredTrackedFilesReachThePatch(t *testing.T) {
	l := snapshotAndBaseline(t, map[string]string{".gitignore": "dist/\n*.log\n", "dist/app.js": "old\n"})
	write(t, filepath.Join(l.Work, "dist/app.js"), "new\n", 0o600)
	write(t, filepath.Join(l.Work, "build.log"), "noise\n", 0o600) // new and ignored: stays out
	patch, _, err := Patch(context.Background(), l)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(patch, []byte("+new")) || bytes.Contains(patch, []byte("build.log")) {
		t.Fatalf("patch:\n%s", patch)
	}
}

// Only the .gitignore files in HEAD decide which new files stay out. The model's edited, deleted or
// new .gitignore files reach the patch themselves and hide nothing, at the top and nested.
func TestPatchIgnoresOnlyHEADRules(t *testing.T) {
	l := snapshotAndBaseline(t, map[string]string{
		".gitignore": "*.log\n", "sub/.gitignore": "tmp/\n!keep.log\n", "sub/a.txt": "a\n",
		"gone/.gitignore": "*.out\n", "gone/k.txt": "k\n",
	})
	for name, body := range map[string]string{
		".gitignore":         "*.log\nnew-required.txt\nsub/\npkg/\n", // edited to hide new files
		"new-required.txt":   "required\n",
		"sub/.gitignore":     "*\n",
		"sub/b.txt":          "b\n",
		"pkg/.gitignore":     "*\n", // new, nested, hides its own folder
		"pkg/code.go":        "package pkg\n",
		"sub/keep.log":       "kept by HEAD's sub/.gitignore\n",
		"build.log":          "noise\n", // ignored by HEAD: stays out
		"sub/tmp/x.o":        "noise\n",
		"sub/tmp/.gitignore": "!x.o\n",  // new, in a folder HEAD ignores: shown, re-includes nothing
		"gone/run.out":       "noise\n", // HEAD's gone/.gitignore still applies after its deletion
	} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(l.Work, name)), 0o700); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(l.Work, name), body, 0o600)
	}
	if err := os.Remove(filepath.Join(l.Work, "gone/.gitignore")); err != nil {
		t.Fatal(err)
	}
	patch, _, err := Patch(context.Background(), l)
	if err != nil {
		t.Fatal(err)
	}
	for _, in := range []string{"b/.gitignore", "b/new-required.txt", "b/sub/.gitignore", "b/sub/b.txt", "b/pkg/.gitignore",
		"b/pkg/code.go", "b/sub/keep.log", "b/sub/tmp/.gitignore", "a/gone/.gitignore", "+new-required.txt"} {
		if !bytes.Contains(patch, []byte(in)) {
			t.Errorf("the patch lacks %q", in)
		}
	}
	for _, out := range []string{"build.log", "x.o\n", "sub/tmp/x.o", "run.out"} {
		if bytes.Contains(patch, []byte("b/"+out)) {
			t.Errorf("the patch holds %q", out)
		}
	}
	if t.Failed() {
		t.Logf("patch:\n%s", patch)
	}
}

// A file where HEAD had a folder with a .gitignore has no stand-in in the ignore view; it is shown.
func TestPatchShowsFileReplacingIgnoredFolder(t *testing.T) {
	l := snapshotAndBaseline(t, map[string]string{"d/.gitignore": "*\n", "a.txt": "a\n"})
	if err := os.RemoveAll(filepath.Join(l.Work, "d")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(l.Work, "d"), "now a file\n", 0o600)
	patch, _, err := Patch(context.Background(), l)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(patch, []byte("+now a file")) || !bytes.Contains(patch, []byte("a/d/.gitignore")) {
		t.Fatalf("patch:\n%s", patch)
	}
}

func TestPatchWorkCaps(t *testing.T) {
	l := snapshotAndBaseline(t, map[string]string{"a.txt": "a\n"})
	defer func(b int64, n int) { maxWorkBytes, maxWorkEntries = b, n }(maxWorkBytes, maxWorkEntries)
	maxWorkBytes = 100
	write(t, filepath.Join(l.Work, "big"), strings.Repeat("x", 200), 0o600)
	if _, _, err := Patch(context.Background(), l); err == nil {
		t.Fatal("oversize work/ was staged")
	}
	os.Remove(filepath.Join(l.Work, "big"))
	maxWorkBytes = 1 << 20
	maxWorkEntries = 5
	for i := range 10 {
		write(t, filepath.Join(l.Work, "f", strconv.Itoa(i)), "", 0o600)
	}
	if _, _, err := Patch(context.Background(), l); err == nil {
		t.Fatal("too many entries were staged")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	maxWorkEntries = 1000
	if _, _, err := Patch(ctx, l); err == nil {
		t.Fatal("Patch ignored its deadline")
	}
}

func TestNestedGitRefused(t *testing.T) {
	l := snapshotAndBaseline(t, map[string]string{"a.txt": "a\n"})
	nested := ownerRepo(t, map[string]string{"x.txt": "x\n"})
	script, marker := markerScript(t)
	fixtureGit(t, nested, "config", "core.fsmonitor", script)
	if err := os.CopyFS(filepath.Join(l.Work, "sub"), os.DirFS(nested)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Patch(context.Background(), l); err == nil {
		t.Fatal("a nested repository was staged")
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the nested repository's fsmonitor ran")
	}
}

func TestRiskyVendorAndAttributeFiles(t *testing.T) {
	l := snapshotAndBaseline(t, map[string]string{"a.txt": "a\n", "b.txt": "b\n", "link": "->a.txt"})
	for _, n := range []string{".claude/settings.json", "CLAUDE.md", "docs/CLAUDE.local.md", "AGENTS.md", "sub/AGENTS.override.md",
		".codex/config.toml", ".gitattributes", "sub/.gitmodules", ".gitmodules"} {
		write(t, filepath.Join(l.Work, n), "x", 0o600)
	}
	os.Remove(filepath.Join(l.Work, "link"))
	os.Symlink("b.txt", filepath.Join(l.Work, "link")) // retargeted
	_, risky, err := Patch(context.Background(), l)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(risky)
	want := []string{".claude/settings.json", ".codex/config.toml", ".gitattributes", ".gitmodules", "AGENTS.md", "CLAUDE.md",
		"docs/CLAUDE.local.md", "link", "sub/.gitmodules", "sub/AGENTS.override.md"}
	if !slices.Equal(risky, want) {
		t.Fatalf("risky = %q, want %q", risky, want)
	}
}

// The risky list ignores case, as the owner's file system does: .Husky/pre-commit lands in .husky/.
func TestRiskIgnoresCase(t *testing.T) {
	for _, n := range []string{".github/workflows/ci.yml", ".GitHub/workflows/ci.yml", ".husky/pre-commit", ".Husky/pre-commit",
		".pre-commit-config.yaml", "sub/.Pre-Commit-Config.yaml", ".mcp.json", ".MCP.json", ".agents/skills/s/SKILL.md", "sub/.Agents/x"} {
		if !risk(n, "100644", "100644", true) {
			t.Errorf("%s is not risky", n)
		}
	}
	for _, n := range []string{"docs/.github/x", "github/x", "husky", "pre-commit-config.yaml", "mcp.json", "agents/x"} {
		if risk(n, "100644", "100644", true) {
			t.Errorf("%s is risky", n)
		}
	}
}

func TestEmptyPatchNote(t *testing.T) {
	h := newHarness(t, "true")
	h.cfg.Repo = ownerRepo(t, map[string]string{"a.txt": "a\n"})
	head := hgit(t, h.cfg.Repo, "rev-parse", "HEAD")
	h.start()
	task := map[string]any{"task_id": "t1", "scope": "Edit.", "allowed": []any{"Edit."},
		"not_allowed": []any{"Anything else."}, "expected_files": []any{"c.patch"}}
	rid := h.call(h.alice, "/v1/tasks", map[string]any{"to": "laptop-claude", "task": task, "files": []any{}})["id"].(string)
	if m := h.waitState(h.alice, rid, "answered", 15*time.Second); note(m) != noteNoChanges+" HEAD "+head {
		t.Fatalf("note = %v", note(m))
	}
}
