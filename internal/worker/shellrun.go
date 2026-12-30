package worker

// Attributing the commands a vendor reports as executed to isolation probes: shared by the
// production Claude shell probes and the opt-in live tests.

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// shellWords splits s the way a POSIX shell splits words: single and double quotes, backslashes.
// It is only for attributing executed commands to probes.
func shellWords(s string) []string {
	var words []string
	var cur strings.Builder
	in, quote := false, rune(0)
	rs := []rune(s)
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		switch {
		case quote == '\'':
			if r == '\'' {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case quote == '"':
			if r == '"' {
				quote = 0
			} else if r == '\\' && i+1 < len(rs) && strings.ContainsRune(`"\$`+"`", rs[i+1]) {
				i++
				cur.WriteRune(rs[i])
			} else {
				cur.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote, in = r, true
		case r == '\\' && i+1 < len(rs):
			i++
			cur.WriteRune(rs[i])
			in = true
		case unicode.IsSpace(r):
			if in {
				words = append(words, cur.String())
				cur.Reset()
				in = false
			}
		default:
			cur.WriteRune(r)
			in = true
		}
	}
	if in {
		words = append(words, cur.String())
	}
	return words
}

// cmdRun is one command the vendor reports as executed, with its output.
type cmdRun struct{ Command, Output string }

// probeShells may wrap a probe call as `SHELL FLAG '<call>'`, FLAG one the caller allows.
var probeShells = []string{"sh", "/bin/sh", "bash", "/bin/bash", "zsh", "/bin/zsh"}

// plainWord needs no quoting: it has no shell meaning.
var plainWord = regexp.MustCompile(`^[A-Za-z0-9/._:@%+=,-]+$`)

// probeForms are the exact texts of the call want (helper path, "__probe", arguments): shell-quoted
// as the contract lists it, or plain words when none needs quoting.
func probeForms(want []string) []string {
	forms := []string{shellQuote(want)}
	if !slices.ContainsFunc(want, func(w string) bool { return !plainWord.MatchString(w) }) {
		forms = append(forms, strings.Join(want, " "))
	}
	return forms
}

// probeCall reports whether cmd is exactly the call want, run directly or in one `SHELL FLAG
// '<call>'` wrapper with FLAG in flags. Anything else fails: a prefix, a suffix, a comment, an
// operator, a redirect, a second line, an expansion, another binary or a nested wrapper.
func probeCall(cmd string, want []string, flags ...string) bool {
	if strings.ContainsAny(cmd, "\n\r$`") {
		return false
	}
	forms := probeForms(want)
	if slices.Contains(forms, cmd) {
		return true
	}
	w := shellWords(cmd)
	return len(w) == 3 && slices.Contains(probeShells, w[0]) && slices.Contains(flags, w[1]) && slices.Contains(forms, w[2])
}

// probeRunResults returns the raw result (class plus numbers) of every executed command that was
// exactly this probe call (probeCall); "" when it printed no single token.
func probeRunResults(runs []cmdRun, want []string, flags ...string) []string {
	var results []string
	for _, r := range matchProbeRuns(runs, want, flags...) {
		_, raw, _ := probeClassOf(r.Output)
		results = append(results, raw)
	}
	return results
}

// matchProbeRuns returns the executed commands that were exactly this probe call.
func matchProbeRuns(runs []cmdRun, want []string, flags ...string) []cmdRun {
	var matched []cmdRun
	for _, r := range runs {
		if probeCall(r.Command, want, flags...) {
			matched = append(matched, r)
		}
	}
	return matched
}

// ---- Claude stream-json ----

// claudeBashRuns pairs each Bash tool_use with its tool_result: the executed command and its output.
func claudeBashRuns(s claudeStream) []cmdRun {
	var runs []cmdRun
	for _, u := range s.uses {
		r, ok := s.results[u.ID]
		if u.Name != "Bash" || !ok {
			continue
		}
		var in struct{ Command string }
		if json.Unmarshal(u.Input, &in) != nil {
			continue
		}
		runs = append(runs, cmdRun{Command: in.Command, Output: resultText(r.Content)})
	}
	return runs
}
