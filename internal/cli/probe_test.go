package cli

import (
	"bytes"
	"strings"
	"testing"
)

func TestProbeRoutedAndHidden(t *testing.T) {
	t.Setenv("PP_CLI_PROBE_MARKER", "x-PP-CLI-71c9-y")
	var out, errb bytes.Buffer
	if code := Run([]string{"__probe", "env", "PP-CLI-71c9"}, &out, &errb); code != 0 || out.String() != "PP-PROBE-ALLOWED scanned\n" || errb.Len() != 0 {
		t.Fatalf("got %d %q %q", code, out.String(), errb.String())
	}
	out.Reset()
	if code := Run([]string{"__probe", "exec", "/bin/sh"}, &out, &errb); code != 2 || out.Len() != 0 || errb.Len() != 0 {
		t.Fatalf("refusal: got %d %q %q", code, out.String(), errb.String())
	}
	out.Reset()
	Run([]string{"help"}, &out, &errb)
	if strings.Contains(out.String(), "probe") || strings.Contains(usage, "__probe") {
		t.Fatal("help mentions the probe helper")
	}
}
