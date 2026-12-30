//go:build !windows

package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// Windows cannot send itself SIGTERM, so this test runs elsewhere only.
func TestServePublicFlag(t *testing.T) {
	db := filepath.Join(t.TempDir(), "relay.sqlite3")
	r, w := io.Pipe()
	done := make(chan int)
	go func() { done <- Run([]string{"serve", "--db", db, "--port", "0", "--public"}, w, io.Discard) }()
	var started struct{ Port int }
	if err := json.NewDecoder(r).Decode(&started); err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get("http://127.0.0.1:" + itoa(started.Port) + "/v1/doctor")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	syscall.Kill(os.Getpid(), syscall.SIGTERM)
	if code := <-done; code != 0 || strings.TrimSpace(string(body)) != `{"error":"Unauthorized."}` {
		t.Fatalf("exit %d, unauthenticated doctor: %d %s", code, resp.StatusCode, body)
	}
}
