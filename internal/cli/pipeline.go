package cli

import (
	"path/filepath"
	"strings"

	p "github.com/atlas-at/peerpulse/internal/protocol"
)

// parseThen reads one --then value, PEER:TASK.json[:FILE,FILE]. A colon always separates fields, except
// the one in a Windows drive or volume name that starts the task path; any other path or file name with a
// colon cannot be written here (file names may never contain one). Nothing is guessed: any empty part is
// refused.
func parseThen(spec string) (peer, taskPath string, files []string, err error) {
	head, rest, _ := strings.Cut(spec, ":")
	vol := filepath.VolumeName(rest) // always "" outside Windows
	parts := append([]string{head}, strings.Split(rest[len(vol):], ":")...)
	if !strings.Contains(spec, ":") || len(parts) > 3 {
		return "", "", nil, usagef("--then is PEER:TASK.json[:FILE,FILE]; a path with a colon is not supported")
	}
	if parts[0] == "" || parts[1] == "" {
		return "", "", nil, usagef("--then needs a peer and a task file before any file list")
	}
	parts[1] = vol + parts[1]
	if peer, err = p.PeerValue(parts[0]); err != nil {
		return "", "", nil, err
	}
	if len(parts) == 3 {
		for _, name := range strings.Split(parts[2], ",") {
			if name == "" {
				return "", "", nil, usagef("--then file list has an empty name")
			}
			files = append(files, name)
		}
	}
	return peer, parts[1], files, nil
}

// thenSteps loads and validates every --then step; files are read from root, as --attach is.
func thenSteps(root string, specs []string) ([]any, error) {
	if len(specs) > p.MaxSteps-1 {
		return nil, fail("A pipeline has at most " + itoa(p.MaxSteps) + " steps: send plus up to " + itoa(p.MaxSteps-1) + " --then.")
	}
	steps := []any{}
	for _, spec := range specs {
		peer, taskPath, names, err := parseThen(spec)
		if err != nil {
			return nil, err
		}
		raw, err := p.LoadJSON(taskPath, p.MaxTask)
		if err != nil {
			return nil, err
		}
		task, err := p.ValidateTask(raw)
		if err != nil {
			return nil, err
		}
		_, wire, err := outgoing(root, names)
		if err != nil {
			return nil, err
		}
		steps = append(steps, map[string]any{"to": peer, "task": task, "files": wire})
	}
	return steps, nil
}

// cmdPipeline is `pipeline ID` (show) and `pipeline cancel ID`.
func cmdPipeline(e *env, args []string) error {
	cancel := len(args) > 0 && args[0] == "cancel"
	if cancel {
		args = args[1:]
	}
	a, err := parseArgs(args, map[string]int{"config": flagValue}, false)
	if err != nil {
		return err
	}
	if err := a.exactly("PIPELINE_ID"); err != nil {
		return err
	}
	if !p.RID.MatchString(a.pos[0]) {
		return fail("Expected the 32-character pipeline id from a send with --then.")
	}
	c, err := client(e, a)
	if err != nil {
		return err
	}
	path, payload := "/v1/pipelines/"+a.pos[0], any(nil)
	if cancel {
		path, payload = path+"/cancel", map[string]any{}
	}
	data, err := c.Object(path, payload, short)
	if err != nil {
		return err
	}
	e.emit(data)
	return nil
}
