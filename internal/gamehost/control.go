package gamehost

import (
	"errors"
	"slices"

	"resin/tavernkeep/internal/worldgen"
)

const (
	ActionRead     = "host.read"
	ActionInfo     = "host.info"
	ActionStart    = "host.start"
	ActionStop     = "host.stop"
	ActionRestart  = "host.restart"
	ActionSelect   = "host.select"
	ActionDelete   = "host.delete"
	ActionGenerate = "host.generate"
	// Available only on the private operator socket. Keep it out of ValidEdit.
	ActionConsole = "host.console"
)

func (r Request) ReadOnly() bool {
	return r.Action == ActionRead || r.Action == ActionInfo
}

func (r Request) NeedsWorld() bool {
	return r.Action == ActionSelect || r.Action == ActionDelete
}

// ValidEdit checks the fields submitted by the website. A read has always
// ignored known edit fields. The host checks the live revision under lock.
func (r Request) ValidEdit() bool {
	switch r.Action {
	case ActionRead:
		return true
	case ActionInfo:
		return r.Edit == (Edit{})
	case ActionStart, ActionStop, ActionRestart, ActionSelect, ActionDelete, ActionGenerate:
		return r.Revision != "" && r.NeedsWorld() == (r.World != "") && (r.Action == ActionGenerate) == (r.Options != nil)
	default:
		return false
	}
}

// Manual operations may use a crashed server. Automatic restart still
// requires confirmation of a clean shutdown.
func IsStopped(state string) bool {
	return state == "stopped" || state == "crashed"
}

func CanStop(state string, restart bool) bool {
	return state == "running" || (state == "starting" && !restart)
}

func HasWorldName(worlds []World, name string) bool {
	return slices.ContainsFunc(worlds, func(w World) bool { return w.Name == name })
}

// The website checks its snapshot before reserving a number. The host
// repeats the check against the configured server before creating files.
func ValidateGeneration(o worldgen.Options, atlas bool) error {
	if err := worldgen.Validate(o); err != nil {
		return errors.New("Invalid world settings. Check the name, seed and options.")
	}
	if (o.Size == "atlas") != atlas {
		return errors.New("The world size no longer matches the assigned package. Refresh and try again.")
	}
	return nil
}
