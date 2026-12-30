package worker

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	p "github.com/atlas-at/peerpulse/internal/protocol"
)

// WorkerConfig is one worker. Only the owner's peerpulse work commands write it; nothing from the
// relay ever changes it.
type WorkerConfig struct {
	Agent, URL, Token, Vendor, Label, Repo, Model, Auth string // Auth: "keychain" | "setup-token"
	From                                                []string
	AllowShell                                          bool
	Timeout                                             time.Duration
}

// InFlight records the one run a worker has going, so Recover can clean it up after a crash.
type InFlight struct {
	RID     string
	Attempt int64
	PGID    int // 0 until Start has returned
	Run     string
}

const maxStateFile = 64 * 1024

// LoadWorkers reads dir/workers/*.json. Every file must be a regular file of mode 0600 owned by us,
// in a folder of ours no wider than 0700: anyone else who could write one could choose its senders.
func LoadWorkers(dir string) ([]WorkerConfig, error) {
	folder := filepath.Join(dir, "workers")
	fi, err := os.Lstat(folder)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() || fi.Mode().Perm()&0o077 != 0 || !ownedByMe(fi) {
		return nil, fmt.Errorf("%s must be a folder of yours with mode 0700", folder)
	}
	ents, err := os.ReadDir(folder)
	if err != nil {
		return nil, err
	}
	var out []WorkerConfig
	for _, e := range ents {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		path := filepath.Join(folder, e.Name())
		raw, err := readPrivate(path)
		if err != nil {
			return nil, err
		}
		var w WorkerConfig
		if err := json.Unmarshal(raw, &w); err != nil || w.Agent+".json" != e.Name() {
			return nil, fmt.Errorf("%s is not a valid worker file", path)
		}
		out = append(out, w)
	}
	return out, nil
}

// readPrivate reads a regular file of ours with mode 0600, checked on the opened file.
func readPrivate(path string) ([]byte, error) {
	f, err := p.OpenRegular(path, maxStateFile)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.Mode().Perm() != 0o600 || !ownedByMe(fi) {
		return nil, fmt.Errorf("%s must be a file of yours with mode 0600", path)
	}
	return io.ReadAll(io.LimitReader(f, maxStateFile))
}

// SaveWorker writes dir/workers/AGENT.json with mode 0600.
func SaveWorker(dir string, w WorkerConfig) error {
	if _, err := p.PeerValue(w.Agent); err != nil {
		return err
	}
	folder := filepath.Join(dir, "workers")
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(w, "", "  ")
	if err != nil {
		return err
	}
	return replacePrivate(filepath.Join(folder, w.Agent+".json"), raw)
}

// replacePrivate replaces path with a new 0600 file, atomically.
func replacePrivate(path string, content []byte) error {
	tmp := path + ".tmp"
	os.Remove(tmp) // left by a crash
	if err := p.PrivateWrite(tmp, content); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func inflightPath(dir, agent string) string {
	return filepath.Join(dir, "state", agent+".inflight.json")
}

// privateDir makes path a folder of ours, not a symlink, narrowed to 0700 if it is wider.
func privateDir(path string) error {
	if err := os.MkdirAll(path, 0o700); err != nil {
		return err
	}
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !fi.IsDir() || !ownedByMe(fi) {
		return fmt.Errorf("%s must be a folder of yours, not a link", path)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return os.Chmod(path, 0o700)
	}
	return nil
}

func writeInFlight(path string, f InFlight) error {
	if err := privateDir(filepath.Dir(path)); err != nil {
		return err
	}
	raw, err := json.Marshal(f)
	if err != nil {
		return err
	}
	return replacePrivate(path, raw)
}

func readInFlight(path string) (InFlight, error) {
	var f InFlight
	if err := privateDir(filepath.Dir(path)); err != nil {
		return f, err
	}
	raw, err := readPrivate(path)
	if err != nil {
		return f, err
	}
	if err := json.Unmarshal(raw, &f); err != nil || !p.RID.MatchString(f.RID) || !runIDPattern.MatchString(f.Run) || f.PGID < 0 {
		return f, fmt.Errorf("%s is not a valid in-flight file", path)
	}
	return f, nil
}

// rateLimit is a sliding one-hour window of accepted tasks per sender, for one worker.
type rateLimit map[string][]time.Time

const ratePerHour = 6

func (r rateLimit) full(sender string, now time.Time) bool {
	var recent []time.Time
	for _, t := range r[sender] {
		if now.Sub(t) < time.Hour {
			recent = append(recent, t)
		}
	}
	r[sender] = recent
	return len(recent) >= ratePerHour
}

func (r rateLimit) add(sender string, now time.Time) { r[sender] = append(r[sender], now) }
