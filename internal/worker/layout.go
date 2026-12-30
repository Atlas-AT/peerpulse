// Package worker runs vendor CLIs for worker tasks: run folders, a scrubbed environment and process groups.
package worker

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
)

// Layout is one run's folders: Work is the vendor's cwd, Tmp its TMPDIR, Git the snapshot's git dir.
type Layout struct{ Root, Work, Tmp, Git string }

var runIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// RunsRoot returns ~/.peerpulse/runs, created 0700 and narrowed to 0700 if it is wider. It refuses
// a symlink, so the chmod and every run folder stay where they belong.
func RunsRoot() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	root := filepath.Join(home, ".peerpulse", "runs")
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", err
	}
	fi, err := os.Lstat(root)
	if err != nil {
		return "", err
	}
	if !fi.IsDir() {
		return "", errors.New("the runs folder " + root + " is not a plain folder")
	}
	if fi.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(root, 0o700); err != nil {
			return "", err
		}
	}
	return root, nil
}

// NewLayout creates a fresh run folder runsRoot/id with work/, work/.peerpulse/in/, tmp/ and git/, all 0700.
func NewLayout(runsRoot, id string) (Layout, error) {
	if !runIDPattern.MatchString(id) {
		return Layout{}, errors.New("invalid run id")
	}
	root := filepath.Join(runsRoot, id)
	l := Layout{Root: root, Work: filepath.Join(root, "work"), Tmp: filepath.Join(root, "tmp"), Git: filepath.Join(root, "git")}
	// Mkdir, not MkdirAll: a run folder that already exists is never reused.
	for _, d := range []string{root, l.Work, filepath.Join(l.Work, ".peerpulse"), filepath.Join(l.Work, ".peerpulse", "in"), l.Tmp, l.Git} {
		if err := os.Mkdir(d, 0o700); err != nil {
			return Layout{}, err
		}
	}
	return l, nil
}

// Remove deletes the run folder. A vendor may have chmodded folders it made to 000, so every real
// folder is made owner-accessible first; WalkDir never follows symlinks. Call it after KillRun.
func (l Layout) Remove() error {
	filepath.WalkDir(l.Root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			os.Chmod(p, 0o700) // before WalkDir reads it
		}
		return nil
	})
	return os.RemoveAll(l.Root)
}

// CheckNotInRepo refuses a runs folder that git sees as part of a repository.
func CheckNotInRepo(dir string, git func(args ...string) error) error {
	if git("-C", dir, "rev-parse", "--git-dir") == nil {
		return errors.New("The runs folder is inside a git repository; move it or remove that repository.")
	}
	return nil
}
