package cli

import (
	"testing"

	p "github.com/atlas-at/peerpulse/internal/protocol"
	"github.com/atlas-at/peerpulse/internal/relay"
)

func TestGroupSendTwiceIsReused(t *testing.T) {
	h := start(t, relay.Options{})
	alice := h.join("alice")
	h.join("bob")
	h.join("codex")
	task := h.task("council-2")
	a := h.ok("send", "--config", alice, "--to", "bob,codex", "--task", task)
	b := h.ok("send", "--config", alice, "--to", "bob,codex", "--task", task)
	if a["group"] == nil || a["group"] != b["group"] {
		t.Fatalf("group ids differ: %v vs %v", a["group"], b["group"])
	}
	reqs := b["requests"].([]any)
	if len(reqs) != 2 {
		t.Fatalf("requests: %v", reqs)
	}
	for _, r := range reqs {
		if r.(map[string]any)["reused"] != true {
			t.Fatalf("not reused: %v", r)
		}
	}
}

func TestGroupIDIgnoresRecipientOrder(t *testing.T) {
	x, y := p.GroupID("t", []string{"b", "a"}), p.GroupID("t", []string{"a", "b"})
	if x != y || !p.Group.MatchString(x) || len(x) != 22 {
		t.Fatalf("%q %q", x, y)
	}
	if x == p.GroupID("u", []string{"a", "b"}) {
		t.Fatal("task id must matter")
	}
}
