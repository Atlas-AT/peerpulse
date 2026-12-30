package cli

import (
	"fmt"
	"strconv"
	"strings"
)

// Flag kinds for a command.
const (
	flagBool  = iota // --dry-run
	flagValue        // --out PATH
	flagMulti        // --attach A --attach B
	flagMany         // --agents a b c
)

type parsed struct {
	opts map[string][]string
	pos  []string
}

type usageError struct{ msg string }

func (e *usageError) Error() string { return e.msg }

func usagef(format string, a ...any) error { return &usageError{fmt.Sprintf(format, a...)} }

// parseArgs accepts flags anywhere among positionals, --flag=value, and
// repeated flags. With remainder set, the first positional or a bare "--"
// ends flag parsing and everything after it is kept as written.
func parseArgs(args []string, flags map[string]int, remainder bool) (*parsed, error) {
	out := &parsed{opts: map[string][]string{}}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			out.pos = append(out.pos, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(a, "--") {
			if remainder {
				out.pos = append(out.pos, args[i:]...)
				break
			}
			out.pos = append(out.pos, a)
			continue
		}
		name, value, inline := strings.Cut(a[2:], "=")
		kind, ok := flags[name]
		if !ok {
			return nil, usagef("unknown option --%s", name)
		}
		switch kind {
		case flagBool:
			if inline {
				return nil, usagef("--%s takes no value", name)
			}
			out.opts[name] = []string{"1"}
		case flagMany:
			if inline {
				out.opts[name] = append(out.opts[name], value)
			}
			for i+1 < len(args) && !strings.HasPrefix(args[i+1], "--") {
				i++
				out.opts[name] = append(out.opts[name], args[i])
			}
			if len(out.opts[name]) == 0 {
				return nil, usagef("--%s needs at least one value", name)
			}
		default:
			if !inline {
				if i+1 >= len(args) {
					return nil, usagef("--%s needs a value", name)
				}
				i++
				value = args[i]
			}
			if kind == flagValue && len(out.opts[name]) > 0 {
				out.opts[name] = nil
			}
			out.opts[name] = append(out.opts[name], value)
		}
	}
	return out, nil
}

func (p *parsed) has(name string) bool { return len(p.opts[name]) > 0 }

func (p *parsed) str(name, fallback string) string {
	if v := p.opts[name]; len(v) > 0 {
		return v[len(v)-1]
	}
	return fallback
}

func (p *parsed) need(name string) (string, error) {
	if !p.has(name) {
		return "", usagef("--%s is required", name)
	}
	return p.str(name, ""), nil
}

func (p *parsed) num(name string, fallback int) (int, error) {
	if !p.has(name) {
		return fallback, nil
	}
	n, err := strconv.Atoi(p.str(name, ""))
	if err != nil {
		return 0, usagef("--%s must be a whole number", name)
	}
	return n, nil
}

func (p *parsed) exactly(names ...string) error {
	if len(p.pos) != len(names) {
		if len(names) == 0 {
			return usagef("unexpected argument %q", p.pos[0])
		}
		return usagef("expected: %s", strings.Join(names, " "))
	}
	return nil
}
