package worker

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Env is the vendor CLI's whole environment: PATH, HOME, LANG and LC_* from ours, the run's
// TMPDIR, TERM=dumb, GIT_CEILING_DIRECTORIES, then extra, then PP_RUN (last, so it always wins).
func Env(l Layout, runsRoot string, extra map[string]string) []string {
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if k == "PATH" || k == "HOME" || k == "LANG" || strings.HasPrefix(k, "LC_") {
			env = append(env, kv)
		}
	}
	env = append(env, "TMPDIR="+l.Tmp, "TERM=dumb", "GIT_CEILING_DIRECTORIES="+runsRoot)
	for _, k := range slices.Sorted(maps.Keys(extra)) {
		env = append(env, k+"="+extra[k])
	}
	return append(env, "PP_RUN="+filepath.Base(l.Root))
}
