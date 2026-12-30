package cli

import (
	"bytes"
	"io"
	"path/filepath"
	"strings"
	"testing"
)

func TestServeCapFlagsMustBePositive(t *testing.T) {
	db := filepath.Join(t.TempDir(), "relay.sqlite3")
	for _, flag := range []string{"--max-rate", "--max-open", "--max-queue"} {
		var errb bytes.Buffer
		code := Run([]string{"serve", "--db", db, "--port", "0", flag, "0"}, io.Discard, &errb)
		if code != 1 || !strings.Contains(errb.String(), flag+" must be at least 1") {
			t.Errorf("%s 0 -> exit %d %q", flag, code, errb.String())
		}
	}
}
