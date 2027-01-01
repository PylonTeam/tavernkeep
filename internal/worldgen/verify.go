package worldgen

import (
	"bufio"
	"encoding/binary"
	"errors"
	"io"
	"os"
)

// Terraria.IO.WorldFile.SaveWorld_Version2 in 1.4.4.9 uses format 279.
// Each section pointer addresses the byte immediately after that section.
type fileHeader struct {
	Version   uint32
	Signature [8]byte
	_         [12]byte // revision and favorites
	Count     uint16
	Sections  [11]int32
}

type worldSettings struct {
	_                         [24]byte // worldgen version and GUID
	ID                        int32
	_                         [16]byte // world boundaries
	Height, Width, Difficulty int32
	_                         [8]byte  // special seed flags
	_                         [9]byte  // creation time and moon type
	_                         [68]byte // tree and background styles
	_                         [8]byte  // spawn
	_                         [31]byte // surface, rock layer, time, day, moon and events
	_                         [8]byte  // dungeon
	Crimson                   byte
}

// BinaryWriter prefixes a UTF-8 string with its 7-bit encoded byte length.
func readText(r *bufio.Reader) (string, error) {
	n, err := binary.ReadUvarint(r)
	if err != nil || n > 256 {
		return "", errors.New("invalid world string")
	}
	b := make([]byte, n)
	_, err = io.ReadFull(r, b)
	return string(b), err
}

type metadata struct {
	worldSettings
	name, seed string
	footer     int64
}

func (m *metadata) read(f *os.File, length int64) error {
	var h fileHeader
	if err := binary.Read(f, binary.LittleEndian, &h); err != nil {
		return err
	}
	if h.Version != 279 || string(h.Signature[:]) != "relogic\x02" || int(h.Count) != len(h.Sections) {
		return errors.New("expected a Terraria 1.4.4.9 world")
	}
	prev := int64(binary.Size(h))
	for _, end := range h.Sections {
		if int64(end) <= prev || int64(end) >= length {
			return errors.New("invalid world section offsets")
		}
		prev = int64(end)
	}
	start := int64(h.Sections[0])
	header := bufio.NewReader(io.NewSectionReader(f, start, int64(h.Sections[1])-start))
	m.footer = prev
	var err error
	if m.name, err = readText(header); err != nil {
		return err
	}
	if m.seed, err = readText(header); err != nil {
		return err
	}
	return binary.Read(header, binary.LittleEndian, &m.worldSettings)
}
