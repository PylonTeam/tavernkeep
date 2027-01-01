package packs

import (
	"bytes"
	"compress/flate"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

type Mod struct {
	Commit     string   `json:"commit,omitempty"` // Added by the web API for builds with known source commits.
	Name       string   `json:"name"`
	Version    string   `json:"version"`
	Hash       string   `json:"hash"` // The embedded tML checksum used by PylonStatus.
	RequiredBy []string `json:"requiredBy,omitempty"`
}

type dependency struct {
	from, name, target string
	optional           bool
}

var badMod = errors.New("invalid tModLoader package")

// BinaryWriter strings have a 7-bit encoded UTF-8 byte count. A missing
// length is a truncation, not an empty string terminating a list.
func text(b *bytes.Buffer) (string, error) {
	left := b.Len()
	n, err := binary.ReadUvarint(b)
	if err != nil || left-b.Len() > 5 || n > uint64(b.Len()) || n > 1<<20 {
		return "", badMod
	}
	raw := b.Next(int(n))
	if !utf8.Valid(raw) {
		return "", badMod
	}
	return string(raw), nil
}

// InspectMod validates a single built file before a pack exists. The host
// checks the complete dependency graph when the operator stages the pack.
func InspectMod(data []byte, name string) (Mod, error) {
	if len(data) > MaxUpload || !ValidUpload(name+".tmod") {
		return Mod{}, badMod
	}
	mod, _, err := parseMod(data, name)
	return mod, err
}

func parseMod(data []byte, name string) (Mod, []dependency, error) {
	b := bytes.NewBuffer(data)
	if string(b.Next(4)) != "TMOD" {
		return Mod{}, nil, badMod
	}
	build, err := text(b)
	if _, ok := version(build); err != nil || !ok || b.Len() < sha1.Size+256+4 {
		return Mod{}, nil, badMod
	}
	checksum := b.Next(sha1.Size)
	b.Next(256) // The Workshop signature is outside the tML checksum.
	size := binary.LittleEndian.Uint32(b.Next(4))
	actual := sha1.Sum(b.Bytes())
	if int(size) != b.Len() || !bytes.Equal(checksum, actual[:]) {
		return Mod{}, nil, errors.New("package size or checksum mismatch")
	}
	internal, err := text(b)
	if err != nil || internal != name {
		return Mod{}, nil, errors.New("filename must match the internal mod name")
	}
	v, err := text(b)
	if _, ok := version(v); err != nil || !ok || b.Len() < 4 {
		return Mod{}, nil, badMod
	}
	mod := Mod{Name: name, Version: v, Hash: hex.EncodeToString(checksum)}
	info, err := modInfo(b)
	if err != nil {
		return Mod{}, nil, err
	}
	refs, err := references(info, mod, build)
	return mod, refs, err
}

// tML writes a table of (path, unpacked length, stored length), followed
// by the file bodies. Read only Info. Never extract or execute an assembly.
func modInfo(b *bytes.Buffer) ([]byte, error) {
	count := binary.LittleEndian.Uint32(b.Next(4))
	if count == 0 || count > 65536 {
		return nil, badMod
	}
	seen := map[string]bool{}
	offset, stored, raw, total := 0, 0, 0, 0
	for range count {
		path, err := text(b)
		if err != nil || !fs.ValidPath(path) || path == "." || strings.ContainsAny(path, "\\:\x00") || seen[path] || b.Len() < 8 {
			return nil, badMod
		}
		seen[path] = true
		n := int(binary.LittleEndian.Uint32(b.Next(4)))
		length := int(binary.LittleEndian.Uint32(b.Next(4)))
		if length < 0 || length > b.Len()-total || n < length || n > 512<<20 {
			return nil, badMod
		}
		if path == "Info" {
			offset, stored, raw = total, length, n
		}
		total += length
	}
	if total != b.Len() || stored == 0 || raw > 1<<20 {
		return nil, badMod
	}
	src := b.Bytes()[offset : offset+stored]
	if stored == raw {
		return src, nil
	}
	r := flate.NewReader(bytes.NewReader(src))
	defer r.Close()
	out, err := io.ReadAll(io.LimitReader(r, int64(raw)+1))
	if err != nil || len(out) != raw {
		return nil, badMod
	}
	return out, nil
}

// BuildProperties.ToBytes encodes lists and the properties themselves with
// empty-string terminators. Empty values of ordinary text fields are valid.
func references(info []byte, mod Mod, build string) ([]dependency, error) {
	b := bytes.NewBuffer(info)
	var refs []dependency
	seen := map[string]bool{}
	for {
		key, err := text(b)
		if err != nil || seen[key] {
			return nil, badMod
		}
		seen[key] = true
		switch key {
		case "":
			if b.Len() != 0 || !seen["version"] {
				return nil, badMod
			}
			return refs, nil
		case "dllReferences", "sortBefore", "sortAfter", "modReferences", "weakReferences":
			for {
				ref, err := text(b)
				if err != nil {
					return nil, badMod
				}
				if ref == "" {
					break
				}
				if key != "modReferences" && key != "weakReferences" {
					continue
				}
				name, target, pinned := strings.Cut(ref, "@")
				if _, ok := version(target); !modName.MatchString(name) || name == mod.Name || pinned && !ok || len(refs) >= 512 {
					return nil, badMod
				}
				refs = append(refs, dependency{mod.Name, name, target, key == "weakReferences"})
			}
		case "author", "version", "displayName", "homepage", "description", "eacPath", "modSource", "buildVersion":
			value, err := text(b)
			if err != nil || key == "version" && value != mod.Version || key == "buildVersion" && value != build {
				return nil, badMod
			}
		case "side":
			if side, err := b.ReadByte(); err != nil || side > 3 {
				return nil, badMod
			}
		case "noCompile", "!playableOnPreview", "translationMod", "libraryMod", "!hideCode", "!hideResources", "includeSource":
			// Presence-only flags.
		default:
			return nil, errors.New("unsupported tModLoader metadata")
		}
	}
}

// System.Version compares missing components as -1, so 1.0 precedes 1.0.0.
func version(s string) ([4]int, bool) {
	v := [4]int{-1, -1, -1, -1}
	if len(s) > 43 {
		return v, false
	}
	parts := strings.Split(s, ".")
	if len(parts) < 2 || len(parts) > 4 {
		return v, false
	}
	for i, part := range parts {
		n, err := strconv.ParseUint(part, 10, 31)
		if err != nil || strconv.Itoa(int(n)) != part {
			return v, false
		}
		v[i] = int(n)
	}
	return v, true
}

func checkDependencies(mods []Mod, refs []dependency) error {
	found := map[string]*Mod{}
	for i := range mods {
		found[mods[i].Name] = &mods[i]
	}
	for _, r := range refs {
		mod, ok := found[r.name]
		if !ok {
			if r.optional {
				continue
			}
			return fmt.Errorf("%s requires %s", r.from, r.name)
		}
		if !r.optional && !slices.Contains(mod.RequiredBy, r.from) {
			mod.RequiredBy = append(mod.RequiredBy, r.from)
		}
		if r.target != "" {
			got, _ := version(mod.Version)
			want, _ := version(r.target)
			if got[0] != want[0] || slices.Compare(got[:], want[:]) < 0 {
				return fmt.Errorf("%s requires %s %s or newer within the same major version, found %s", r.from, r.name, r.target, mod.Version)
			}
		}
	}
	return nil
}
