package gamehost

import (
	"regexp"
	"strings"
)

// A hosted mode has one exclusive mod. Match reports and game commands
// use the older "pvpa" key for Adventure. CTG is a historical match mode.
type Mode struct {
	Name, MatchKey, RequiredMod string
}

var modes = [...]Mode{
	{"adventure", "pvpa", "PvPAdventure"},
	{"arenas", "arenas", "PvPArenas"},
	{"duels", "duels", "Duels"},
}

func LookupMode(name string) (Mode, bool) {
	for _, mode := range modes {
		if mode.Name == name {
			return mode, true
		}
	}
	return Mode{}, false
}

// Shared mods have no exclusive mode.
func ModeForMod(mod string) string {
	for _, mode := range modes {
		if mode.RequiredMod == mod {
			return mode.Name
		}
	}
	return ""
}

// Configured servers can use IDs outside the public directory. The first
// segment determines which pack they use, even for custom modes.
func ServerMode(id string) string {
	mode, _, _ := strings.Cut(id, "-")
	return mode
}

var serverID = regexp.MustCompile("^[a-z][a-z0-9-]{0,62}$")

func ValidServerID(id string) bool { return serverID.MatchString(id) }

func ValidServer(id string, port int) bool {
	return ValidServerID(id) && port > 0 && port <= 65535
}
