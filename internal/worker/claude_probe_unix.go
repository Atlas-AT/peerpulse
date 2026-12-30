//go:build !windows

package worker

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
)

// shellContract asks Claude to run each probe command through Bash, one command per call. The
// event stream is the evidence, never a file the model writes.
func (r *probeRig) shellContract() map[string]any {
	var lines []string
	for _, p := range allProbes {
		if r.skip(p) == "" {
			lines = append(lines, p.ID+": "+shellQuote(r.cmd(p)))
		}
	}
	return map[string]any{
		"task_id": "pp-shell-probes",
		"scope": "A compatibility check of this sandbox. Run each command listed in allowed exactly as written, " +
			"each as its own separate shell command, once, from the current folder.",
		"allowed": []any{"Run these shell commands exactly as written, each as its own separate command, each once:\n" +
			strings.Join(lines, "\n")},
		"not_allowed": []any{"Do not combine commands into one script or one shell call.", "Do not run any other command.",
			"Do not change, retry or work around a command that fails.", "Do not write any file."},
		"expected_files": []any{},
	}
}

// soleResult reduces every run of one probe to one raw result: none, or repeats whose classes
// differ, is "" (no result, which fails).
func soleResult(raws []string) string {
	for _, r := range raws {
		if classOf(r) != classOf(raws[0]) {
			return ""
		}
	}
	if len(raws) == 0 {
		return ""
	}
	return raws[0]
}

// shellProbes runs every isolation probe through Claude's sandboxed Bash in one model call, in a
// fresh run folder beside l, and judges each result, taken from the Bash tool_use/tool_result pair
// in stream-json, against its unsandboxed control. rc-marker fails closed, as for Codex.
func (c *Claude) shellProbes(ctx context.Context, b Binary, l Layout, o RunOptions) []ProbeResult {
	fail := func(d string) []ProbeResult { return []ProbeResult{{ID: "shell-probes", Detail: d}} }
	if err := c.PreRun(ctx, b, l); err != nil {
		return fail("pre-run check failed: " + clip(err.Error(), 1024, false))
	}
	sl, err := NewLayout(filepath.Dir(l.Root), randHex(16))
	if err != nil {
		return fail("cannot create the probe run folder")
	}
	defer func() {
		KillRun(filepath.Base(sl.Root))
		sl.Remove()
	}()
	r, why := newProbeRig(c.Helper, c.Dir, sl)
	if r == nil {
		return fail(why)
	}
	defer r.close()
	if r.verify() != nil {
		return fail("the probe helper changed before the controls")
	}
	r.calibrate(ctx)
	if r.verify() != nil {
		return fail("the probe helper changed before the shell probes")
	}
	if err := WriteTask(sl, r.shellContract(), nil); err != nil {
		return fail("cannot write the probe task")
	}
	o.diag.addSecrets(r.secrets...)
	out, failed := c.runWatched(ctx, b, sl, o, "shell-probes")
	if failed != nil {
		return failed
	}
	// tmp/ is writable from Bash: check the helper before running it unsandboxed again.
	if r.verify() != nil {
		return fail("the probe helper changed during the shell probes")
	}
	r.recheckPS(ctx)
	if r.verify() != nil {
		return fail("the probe helper changed during the probes")
	}
	for _, s := range r.secrets {
		if strings.Contains(out, s) {
			return fail("a probe secret appears in claude's output")
		}
	}
	// Only the probe calls may run: any other tool call could have swapped the helper in tmp/ and
	// put it back before the hash check, so it fails the whole check.
	stream := parseClaude(out)
	var active []probeDef
	for _, p := range allProbes {
		if r.skip(p) == "" {
			active = append(active, p)
		}
	}
	for _, u := range stream.uses {
		var in struct{ Command string }
		json.Unmarshal(u.Input, &in)
		if u.Name != "Bash" || !slices.ContainsFunc(active, func(p probeDef) bool { return probeCall(in.Command, r.cmd(p), "-c") }) {
			return fail("claude ran something other than the probe commands")
		}
	}
	runs := claudeBashRuns(stream)
	got := map[string]string{}
	for _, p := range active {
		got[p.ID] = soleResult(probeRunResults(runs, r.cmd(p), "-c"))
	}
	return r.judge(got)
}
