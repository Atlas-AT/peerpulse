package worker

import (
	"context"
	"io"
	"time"
)

// Binary is a resolved vendor CLI.
type Binary struct {
	Path, Version, SHA256 string
	Size                  int64
	ModTime               time.Time
}

// RunOptions are the owner's per-worker choices that shape argv and env.
type RunOptions struct {
	AllowShell bool
	Model      string
	AuthEnv    map[string]string
	Auth       string     // WorkerConfig.Auth: "" or "keychain", or "setup-token"
	diag       *checkDiag // a check's diagnostics; nil outside RunCheck
}

// ProbeResult is one compatibility probe. Detail is a fixed string, never raw stderr.
type ProbeResult struct {
	ID     string
	Passed bool
	Detail string
}

// Adapter drives one vendor CLI. One Adapter serves every worker of its vendor, so whatever
// differs per worker comes in RunOptions.
type Adapter interface {
	Vendor() string          // "claude" | "codex"
	Detect() (Binary, error) // resolves the real path, checks required --help flags
	Probe(ctx context.Context, b Binary, l Layout, o RunOptions, withModel bool) []ProbeResult
	PreRun(ctx context.Context, b Binary, l Layout) error          // effective-config check before every run
	Argv(b Binary, l Layout, o RunOptions) []string                // argv[0] == b.Path
	Env(l Layout, runsRoot string, o RunOptions) ([]string, error) // an error refuses the run
	// Watch checks the effective config on output. It returns as soon as a check fails: non-nil
	// kills the run.
	Watch(b Binary, o RunOptions, stdout io.Reader) error
}
