package cli

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/atlas-at/peerpulse/internal/relay"
)

func TestAdminRefusesMissingDB(t *testing.T) {
	h := start(t, relay.Options{})
	typo := filepath.Join(h.dir, "typo.sqlite3")
	for _, args := range [][]string{{"invite", "x"}, {"agents"}, {"remove", "x"}} {
		h.run(1, append([]string{"admin", "--db", typo}, args...)...)
		if _, err := os.Stat(typo); err == nil {
			t.Fatalf("admin %v created %s", args, typo)
		}
	}
}
