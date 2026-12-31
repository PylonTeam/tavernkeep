package worldgen

import (
	"bufio"
	"compress/gzip"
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

func verifyWorld(path string, o Options) error {
	size := sizes[o.Size]
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	var settings metadata
	if err = settings.read(f, info.Size()); err != nil {
		return err
	}
	if settings.name != o.Name {
		return errors.New("unexpected world name")
	}
	if settings.seed == "" || (o.Seed != "" && settings.seed != o.Seed) {
		return errors.New("unexpected world seed")
	}
	if int(settings.Width) != size.width || int(settings.Height) != size.height || int(settings.Difficulty) != difficulties[o.Difficulty]-1 {
		return errors.New("unexpected world size or difficulty")
	}
	if settings.Crimson > 1 || (o.Evil != "random" && int(settings.Crimson) != evils[o.Evil]-2) {
		return errors.New("unexpected world evil")
	}

	// The footer is written last and repeats the name and ID.
	footer := bufio.NewReader(io.NewSectionReader(f, settings.footer, info.Size()-settings.footer))
	marker, err := footer.ReadByte()
	if err != nil || marker != 1 {
		return errors.New("missing world footer")
	}
	finalName, err := readText(footer)
	var finalID int32
	if err != nil || finalName != settings.name || binary.Read(footer, binary.LittleEndian, &finalID) != nil || finalID != settings.ID {
		return errors.New("inconsistent world footer")
	}
	if _, err := footer.ReadByte(); err != io.EOF {
		return errors.New("unexpected data after world footer")
	}
	return nil
}

// A .twld is a gzipped, unnamed TagCompound. Read through its checksum.
func verifyModData(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("invalid world sidecar")
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	r, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer r.Close()
	var root [3]byte
	if _, err := io.ReadFull(r, root[:]); err != nil || root != [3]byte{10, 0, 0} {
		return errors.New("invalid tModLoader world data")
	}
	_, err = io.Copy(io.Discard, r)
	return err
}
