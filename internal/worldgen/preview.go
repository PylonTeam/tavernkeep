package worldgen

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// At most 1600 × 450 little-endian uint16 cells, plus room for gzip overhead.
const MaxPreviewBytes = 1600*450*2 + 64<<10

// Preview is immutable once published. Status responses advertise only its
// dimensions and sequence. The compressed cells travel over a separate read.
type Preview struct {
	Sequence    uint32 `json:"sequence"`
	Width       int    `json:"width"`
	Height      int    `json:"height"`
	WorldWidth  int    `json:"worldWidth"`
	WorldHeight int    `json:"worldHeight"`
	Gzip        []byte `json:"-"`
}

// AtlasGen atomically replaces a single file before announcing its sequence.
// Files can race ahead of stdout. Skip a stale or damaged frame and let the
// next announcement try again, including while the world is being saved.
func (p *Progress) readPreview(line, temp string, size worldSize) bool {
	text, ok := strings.CutPrefix(line, "PYLON_PREVIEW ")
	if !ok {
		return false
	}
	seq, err := strconv.ParseUint(text, 10, 32)
	if err != nil || seq == 0 || p.Preview != nil && uint32(seq) <= p.Preview.Sequence {
		return false
	}
	path := filepath.Join(temp, "pylon-preview.bin")
	entry, err := os.Lstat(path)
	if err != nil || !entry.Mode().IsRegular() {
		return false
	}
	file, err := os.OpenFile(path, os.O_RDONLY|previewOpenFlags, 0)
	if err != nil {
		return false
	}
	defer file.Close()
	info, err := file.Stat()
	const header = 24
	if err != nil || !os.SameFile(entry, info) || !singlePreviewFile(file, info) ||
		info.Size() <= header || info.Size() > header+MaxPreviewBytes {
		return false
	}
	frame, err := io.ReadAll(io.LimitReader(file, info.Size()+1))
	if err != nil || int64(len(frame)) != info.Size() || string(frame[:4]) != "PYM1" {
		return false
	}
	stride := max(1, (size.width+1599)/1600, (size.height+449)/450)
	width, height := (size.width+stride-1)/stride, (size.height+stride-1)/stride
	u32 := binary.LittleEndian.Uint32
	if u32(frame[4:]) != uint32(seq) || u32(frame[8:]) != uint32(width) || u32(frame[12:]) != uint32(height) ||
		u32(frame[16:]) != uint32(size.width) || u32(frame[20:]) != uint32(size.height) {
		return false
	}
	// Verify a single member including the gzip checksum, without allocating
	// a second map or trusting the announced uncompressed size.
	payload := bytes.NewReader(frame[header:])
	z, err := gzip.NewReader(payload)
	if err != nil {
		return false
	}
	z.Multistream(false)
	want := int64(width * height * 2)
	n, err := io.Copy(io.Discard, io.LimitReader(z, want+1))
	if z.Close() != nil || err != nil || n != want || payload.Len() != 0 {
		return false
	}
	p.Preview = &Preview{Sequence: uint32(seq), Width: width, Height: height,
		WorldWidth: size.width, WorldHeight: size.height, Gzip: frame[header:]}
	return true
}
