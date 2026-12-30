package cli

import "fmt"

func cmdWork(e *env, _ []string) error {
	fmt.Fprintln(e.err, "peerpulse work is not supported on Windows")
	return exitCode(1)
}

func workerChecks() []any { return nil }
