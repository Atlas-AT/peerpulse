package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// ErrNeedsCheck: the worker has no passed check for its options and its current binary.
var ErrNeedsCheck = errors.New("run peerpulse work --check")

// ErrNeedsModel: a Claude worker joined without --model runs on the account's default model, which
// the init check cannot pin (it compares the full model ID).
var ErrNeedsModel = errors.New("this Claude worker has no full model ID (claude-...): ask the owner for a new machine invite and join again with --model AGENT=MODEL, a full model ID such as claude-sonnet-5-5")

// ErrSetupTokenProbe: setup-token puts a token in Claude's environment, so it needs the ps -E probe
// to have proven that environment unreadable from a sandbox.
var ErrSetupTokenProbe = errors.New("setup-token needs a passed ps-env probe: turn on --allow-shell for this worker and run peerpulse work --check")

// CheckState is the last `peerpulse work --check` of one worker, at Dir/state/AGENT.check.json.
// AllowShell, Model and Auth are the options it was run with: changing any needs a new check.
// InitModel is the model the init event reported (what Model resolved to), for the owner only.
type CheckState struct {
	Vendor     string
	Binary     Binary
	Probes     []ProbeResult
	At         time.Time
	Passed     bool
	AllowShell bool
	Model      string
	Auth       string
	InitModel  string
}

func checkPath(dir, agent string) string { return filepath.Join(dir, "state", agent+".check.json") }

// LoadCheck reads a worker's check state; it must be a 0600 file of ours.
func LoadCheck(dir, agent string) (CheckState, error) {
	var c CheckState
	if err := privateDir(filepath.Join(dir, "state")); err != nil {
		return c, err
	}
	raw, err := readPrivate(checkPath(dir, agent))
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return c, fmt.Errorf("%s is not a valid check file", checkPath(dir, agent))
	}
	return c, nil
}

func saveCheck(dir, agent string, c CheckState) error {
	if err := privateDir(filepath.Join(dir, "state")); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return replacePrivate(checkPath(dir, agent), raw)
}

func probePassed(res []ProbeResult, id string) bool {
	return slices.ContainsFunc(res, func(r ProbeResult) bool { return r.ID == id && r.Passed })
}

// CheckReady is nil only when ReadyBinary is.
func CheckReady(dir string, a Adapter, w WorkerConfig) error {
	_, err := ReadyBinary(dir, a, w)
	return err
}

// ReadyBinary returns the checked binary for w without running anything: w must have a passed
// check made with its current options, setup-token needs a passed ps-env probe, PATH must still
// resolve to the checked path (for an adapter that can Resolve), and the file there must match the
// check in size and mtime, then in SHA-256. The run executes exactly the returned path.
func ReadyBinary(dir string, a Adapter, w WorkerConfig) (Binary, error) {
	if needsModel(w) {
		return Binary{}, ErrNeedsModel
	}
	c, err := LoadCheck(dir, w.Agent)
	if err != nil || !c.Passed || c.Vendor != w.Vendor || a.Vendor() != w.Vendor ||
		c.AllowShell != w.AllowShell || c.Model != w.Model || c.Auth != w.Auth || c.Binary.Path == "" {
		return Binary{}, ErrNeedsCheck
	}
	if w.Auth == "setup-token" && !probePassed(c.Probes, "ps-env") {
		return Binary{}, ErrSetupTokenProbe
	}
	if r, ok := a.(interface{ Resolve() (string, error) }); ok {
		if path, err := r.Resolve(); err != nil || path != c.Binary.Path {
			return Binary{}, ErrNeedsCheck
		}
	}
	fi, err := os.Lstat(c.Binary.Path)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() != c.Binary.Size || !fi.ModTime().Equal(c.Binary.ModTime) {
		return Binary{}, ErrNeedsCheck
	}
	if b, err := hashBinary(c.Binary.Path, c.Binary.Version); err != nil || !sameBinary(b, c.Binary) {
		return Binary{}, ErrNeedsCheck
	}
	return c.Binary, nil
}

// needsModel: a Claude worker runs only on a full model ID, the form the init check compares.
func needsModel(w WorkerConfig) bool {
	return w.Vendor == "claude" && !strings.HasPrefix(w.Model, "claude-")
}

func sameBinary(a, b Binary) bool {
	return a.Path == b.Path && a.Size == b.Size && a.ModTime.Equal(b.ModTime) && a.SHA256 == b.SHA256
}

// Test seams: the cleanup RunCheck does, the real one in production.
var checkKillRun, checkRemove = KillRun, Layout.Remove

// RunCheck detects w's vendor binary, runs its probes in a fresh run folder (withModel spends model
// calls) and saves the result. It passes only if every probe passed, the binary did not change, and
// the run's processes were killed and its folder removed. A failed cleanup also returns an error; a
// folder whose processes may live is kept, for SweepStale. Before anything runs, any earlier result
// is removed, so a check that fails, panics, is killed or cannot be saved leaves the worker unchecked;
// if it cannot be removed, nothing runs.
// It replaces DiagPath's diagnostics, written even when the check fails or is interrupted.
func RunCheck(ctx context.Context, dir, runsRoot string, a Adapter, w WorkerConfig, withModel bool) (CheckState, error) {
	// A check never leaves an earlier check's diagnostics behind to be read as its own.
	if err := os.Remove(DiagPath(dir, w.Agent)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return CheckState{}, err
	}
	if err := ctx.Err(); err != nil { // canceled: no secrets, no claude, no new check state
		return CheckState{}, err
	}
	if err := os.Remove(checkPath(dir, w.Agent)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return CheckState{}, fmt.Errorf("the earlier check could not be removed, so nothing was run: %w", err)
	}
	if needsModel(w) {
		return CheckState{}, ErrNeedsModel
	}
	b, err := a.Detect()
	if err != nil {
		return CheckState{}, err
	}
	l, err := NewLayout(runsRoot, randHex(16))
	if err != nil {
		return CheckState{}, err
	}
	d := newCheckDiag(w.Token)
	o := RunOptions{AllowShell: w.AllowShell, Model: w.Model, Auth: w.Auth, diag: d}
	res := a.Probe(ctx, b, l, o, withModel)
	passed := len(res) > 0 && !slices.ContainsFunc(res, func(r ProbeResult) bool { return !r.Passed })
	var cleanupErr error
	if _, err := checkKillRun(filepath.Base(l.Root)); err != nil {
		cleanupErr = fmt.Errorf("the check's processes could not be confirmed stopped; its run folder %s is kept: %w", l.Root, err)
	} else if err := checkRemove(l); err != nil {
		cleanupErr = fmt.Errorf("the check's run folder %s could not be removed: %w", l.Root, err)
	}
	if cleanupErr != nil {
		res, passed = append(res, ProbeResult{ID: "cleanup", Detail: cleanupErr.Error()}), false
	}
	if after, err := a.Detect(); err != nil || !sameBinary(after, b) {
		res, passed = append(res, ProbeResult{ID: "binary", Detail: "the binary changed during the check"}), false
	}
	if err := privateDir(filepath.Join(dir, "state")); err != nil || d.save(DiagPath(dir, w.Agent)) != nil {
		res, passed = append(res, ProbeResult{ID: "diagnostics", Detail: "the diagnostics file could not be written"}), false
	}
	c := CheckState{Vendor: a.Vendor(), Binary: b, Probes: res, At: time.Now().UTC(), Passed: passed,
		AllowShell: w.AllowShell, Model: w.Model, Auth: w.Auth, InitModel: d.initModel}
	return c, errors.Join(cleanupErr, saveCheck(dir, w.Agent, c))
}
