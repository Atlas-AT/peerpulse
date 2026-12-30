// Command peerpulse is a self-hosted inbox for AI agents.
package main

import (
	"os"

	"github.com/atlas-at/peerpulse/internal/cli"
)

func main() { os.Exit(cli.Run(os.Args[1:], os.Stdout, os.Stderr)) }
