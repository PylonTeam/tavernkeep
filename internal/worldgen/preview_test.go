package worldgen

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func previewFrame(t *testing.T, seq uint32, rawBytes int) []byte {
	t.Helper()
	b := bytes.NewBufferString("PYM1")
	if err := binary.Write(b, binary.LittleEndian, [5]uint32{seq, 1600, 450, 6400, 1800}); err != nil {
		t.Fatal(err)
	}
	z := gzip.NewWriter(b)
	if _, err := z.Write(bytes.Repeat([]byte{0x71}, rawBytes)); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestPreviewProgress(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pylon-preview.bin")
	put := func(frame []byte) {
		t.Helper()
		if err := os.WriteFile(path, frame, 0600); err != nil {
			t.Fatal(err)
		}
	}
	var p Progress
	size := sizes["medium"]
	const rawBytes = 1600 * 450 * 2
	frame := previewFrame(t, 1, rawBytes)
	put(frame)
	for _, line := range []string{"PYLON_PREVIEW 0", "PYLON_PREVIEW 1 ", "PYLON_PREVIEW 1x", "* PYLON_PREVIEW 1", "PYLON_PREVIEW 4294967297", "PYLON_PREVIEW 2"} {
		if p.readPreview(line, dir, size) {
			t.Fatalf("accepted %q", line)
		}
	}
	if !p.readPreview("PYLON_PREVIEW 1", dir, size) || !bytes.Equal(p.Preview.Gzip, frame[24:]) {
		t.Fatal("lost the original compressed payload")
	}
	data, err := json.Marshal(p.Preview)
	if err != nil || string(data) != `{"sequence":1,"width":1600,"height":450,"worldWidth":6400,"worldHeight":1800}` {
		t.Fatalf("unexpected status metadata: %s (%v)", data, err)
	}
	old := p.Preview
	if p.readPreview("PYLON_PREVIEW 1", dir, size) {
		t.Fatal("repeated sequence")
	}
	// A replacement can win the race with a previous stdout announcement.
	newer := previewFrame(t, 3, rawBytes)
	put(newer)
	if p.readPreview("PYLON_PREVIEW 2", dir, size) || !p.readPreview("PYLON_PREVIEW 3", dir, size) ||
		p.Preview.Sequence != 3 || old.Sequence != 1 || !bytes.Equal(old.Gzip, frame[24:]) {
		t.Fatal("reused a snapshot or accepted the wrong frame")
	}
	put(frame)
	if p.readPreview("PYLON_PREVIEW 1", dir, size) || p.Preview.Sequence != 3 {
		t.Fatal("regressed a frame")
	}
}

func TestPreviewValidation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pylon-preview.bin")
	// Height dictates a stride of five. Width and height both round up.
	size := worldSize{width: 6401, height: 1801}
	const rawBytes = 1281 * 361 * 2
	frame := func(bytes int) []byte {
		b := previewFrame(t, 2, bytes)
		for i, v := range []uint32{1281, 361, 6401, 1801} {
			binary.LittleEndian.PutUint32(b[8+4*i:], v)
		}
		return b
	}
	good := frame(rawBytes)
	write := func(b []byte) {
		t.Helper()
		if err := os.WriteFile(path, b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	var p Progress
	write(good)
	if !p.readPreview("PYLON_PREVIEW 2", dir, size) {
		t.Fatal("rejected a valid preview with an uneven sampling stride")
	}
	old := &Preview{Sequence: 1}
	p.Preview = old
	reject := func(b []byte) {
		t.Helper()
		write(b)
		if p.readPreview("PYLON_PREVIEW 2", dir, size) || p.Preview != old {
			t.Fatal("invalid preview replaced the last good frame")
		}
	}
	for _, offset := range []int{0, 4, 8, 12, 16, 20, 24, len(good) - 5} {
		b := bytes.Clone(good)
		b[offset] ^= 1
		reject(b)
	}
	reject(good[:23])
	reject(good[:len(good)-1])
	reject(append(bytes.Clone(good), 0))
	reject(append(bytes.Clone(good), frame(0)[24:]...))
	reject(frame(rawBytes - 2))
	reject(frame(rawBytes + 2))
	reject(append(bytes.Clone(good), make([]byte, MaxPreviewBytes)...))
}

func TestPreviewRejectsLinks(t *testing.T) {
	target := filepath.Join(t.TempDir(), "target")
	if err := os.WriteFile(target, previewFrame(t, 1, 1600*450*2), 0600); err != nil {
		t.Fatal(err)
	}
	for name, link := range map[string]func(string, string) error{"hard": os.Link, "symbolic": os.Symlink} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := link(target, filepath.Join(dir, "pylon-preview.bin")); err != nil {
				t.Skip(err)
			}
			var p Progress
			if p.readPreview("PYLON_PREVIEW 1", dir, sizes["medium"]) {
				t.Fatal("accepted linked preview")
			}
		})
	}
}
