// Package worldgen shares tModLoader launch settings and console input encoding.
package worldgen

import (
	"encoding/binary"
	"runtime"
	"unicode/utf16"
)

// Host is trusted operator configuration. Args contains a literal prefix such
// as ["/opt/tml/tModLoader.dll"] for /usr/bin/dotnet. Use a separate tML
// installation for generation, since tML puts logs in its install directory.
type Host struct {
	Executable string   `json:"executable"`
	Args       []string `json:"args"`
	Dir        string   `json:"dir"`
}

// ConsoleInput uses tModLoader's redirected stdin encoding on each platform.
func ConsoleInput(text string) []byte {
	if runtime.GOOS == "windows" { // tML Program.InitializeConsoleEncoding
		buf, _ := binary.Append(nil, binary.LittleEndian, utf16.Encode([]rune(text)))
		return buf
	}
	return []byte(text)
}
