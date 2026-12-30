package worker

import "context"

func codexSandboxProbes(context.Context, string, string, Binary, Layout, []string) []ProbeResult {
	return []ProbeResult{{ID: "sandbox-probes", Detail: "codex workers run only on macOS and Linux"}}
}

func (c *Claude) shellProbes(context.Context, Binary, Layout, RunOptions) []ProbeResult {
	return []ProbeResult{{ID: "shell-probes", Detail: "claude workers run only on macOS and Linux"}}
}
