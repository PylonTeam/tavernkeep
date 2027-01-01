package gamehost

import (
	"strings"
	"testing"
)

func TestHostedModes(t *testing.T) {
	want := []Mode{
		{"adventure", "pvpa", "PvPAdventure"},
		{"arenas", "arenas", "PvPArenas"},
		{"duels", "duels", "Duels"},
	}
	if len(modes) != len(want) {
		t.Fatalf("unexpected hosted modes: %+v", modes)
	}
	for _, m := range want {
		if got, ok := LookupMode(m.Name); !ok || got != m || ModeForMod(m.RequiredMod) != m.Name {
			t.Errorf("inconsistent mode or required mod for %s: %+v", m.Name, got)
		}
	}
	for _, name := range []string{"", "pvpa", "ctg", "Adventure", "duels-1", "sandbox"} {
		if _, ok := LookupMode(name); ok {
			t.Errorf("unexpected deployable mode %q", name)
		}
	}
	for _, mod := range []string{"Pylon", "AtlasGen", "PvPFramework", "duels"} {
		if got := ModeForMod(mod); got != "" {
			t.Errorf("%s unexpectedly restricted to %s", mod, got)
		}
	}
}

func TestConfiguredServerIDs(t *testing.T) {
	for id, mode := range map[string]string{
		"adventure-4": "adventure", "arenas": "arenas", "duels-test-3": "duels", "sandbox-1": "sandbox",
	} {
		if !ValidServer(id, 49100) || ServerMode(id) != mode {
			t.Errorf("unexpected mode for %q: %q", id, ServerMode(id))
		}
	}
	for _, id := range []string{"", "-a", "1a", "Arenas", "duels_1", "a/b", strings.Repeat("a", 64)} {
		if ValidServerID(id) || ValidServer(id, 7777) {
			t.Errorf("accepted invalid server ID %q", id)
		}
	}
	if !ValidServerID(strings.Repeat("a", 63)) || ValidServer("a", 0) || ValidServer("a", 65536) {
		t.Fatal("server ID length or port bounds changed")
	}
}
