package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

// Wire formats from Pylon/Common/ServerStatus. Each extension is optional
// and is accepted only as a whole, independently of the preceding frames.
const (
	populationTag   = "PylonStatus\x01"
	detailsTag      = "PylonStatus\x02"
	steamIDsTag     = "PylonStatus\x04"
	worldNameTag    = "PylonStatus\x05"
	worldTimeTag    = "PylonStatus\x06"
	maxWorldPayload = len(worldNameTag) + 1 + 255
	fullReason      = "\x02\x10CLI.ServerIsFull\x00"
	maxDetailsBytes = 32 * 1024
)

type serverProbeResult struct {
	State             string
	Players, Capacity *int
	ResponseMS        *int
	Details           *serverDetails
}

type serverDetails struct {
	Mods             []serverMod
	Match            *serverMatch
	WorldName        string
	WorldGeneratedAt int64
}

type serverMod struct {
	Name        string `json:"name"`
	Version     string `json:"version"`
	Hash        string `json:"hash"`
	HashDiffers bool   `json:"hashDiffers,omitempty"`
}

type serverMatch struct {
	StageID        string         `json:"stageId"`
	IsPlaying      bool           `json:"isPlaying"`
	IsPaused       bool           `json:"isPaused"`
	Clock          string         `json:"clock"`
	Seconds        int            `json:"seconds"`
	ArenaName      string         `json:"arenaName"`
	BossType       int            `json:"bossType"`
	RedBossDamage  int            `json:"redBossDamage"`
	BlueBossDamage int            `json:"blueBossDamage"`
	Players        []serverPlayer `json:"players,omitempty"`
}

type serverPlayer struct {
	Name      string `json:"name"`
	Team      int    `json:"team"`
	Kills     int    `json:"kills"`
	Deaths    int    `json:"deaths"`
	Assists   int    `json:"assists"`
	SteamID   uint64 `json:"steamId,string,omitempty"`
	AvatarURL string `json:"avatarUrl,omitempty"`
}

// Only the fixed registry supplies addresses and the tModLoader network version.
// Never continue into login, mod downloads or authentication.
func probeServer(ctx context.Context, address, version string) serverProbeResult {
	if len(version) > 512 || strings.TrimSpace(version) == "" || !utf8.ValidString(version) {
		return serverProbeResult{State: "incompatible"}
	}
	// BinaryWriter prefixes the UTF-8 byte length with a 7-bit encoded integer.
	hello := binary.AppendUvarint([]byte{0, 0, 1}, uint64(len(version)))
	hello = append(hello, version...)
	hello = append(hello, populationTag...)
	if len(hello) > 512 {
		return serverProbeResult{State: "incompatible"}
	}
	binary.LittleEndian.PutUint16(hello, uint16(len(hello)))

	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", address)
	if err != nil {
		return probeFailure(err)
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		return probeFailure(err)
	}
	stop := context.AfterFunc(ctx, func() { conn.SetDeadline(time.Now()) })
	defer stop()
	if _, err := conn.Write(hello); err != nil {
		return probeFailure(err)
	}

	result := readServerReply(conn)
	if result.State != "online" {
		return result
	}
	// Measure only the first reply. Legacy servers can keep the socket open.
	ms := int((time.Since(start) + time.Millisecond - 1) / time.Millisecond)
	result.ResponseMS = &ms
	if result.Players == nil {
		return result
	}
	if optional := time.Now().Add(250 * time.Millisecond); optional.Before(deadline) {
		deadline = optional
	}
	if err := conn.SetReadDeadline(deadline); err != nil {
		return result
	}
	result.Details = readServerDetails(conn)
	return result
}

func probeFailure(err error) serverProbeResult {
	var netErr net.Error
	switch {
	case errors.Is(err, syscall.ECONNREFUSED), runtime.GOOS == "windows" && errors.Is(err, syscall.Errno(10061)): // WSAECONNREFUSED
		return serverProbeResult{State: "refused"}
	case errors.As(err, &netErr) && netErr.Timeout():
		return serverProbeResult{State: "timeout"}
	case errors.Is(err, io.ErrUnexpectedEOF):
		return serverProbeResult{State: "incompatible"}
	default:
		return serverProbeResult{State: "unavailable"}
	}
}

func readStatusHeader(r io.Reader) (byte, int, error) {
	var header [3]byte
	_, err := io.ReadFull(r, header[:])
	return header[2], int(binary.LittleEndian.Uint16(header[:])) - len(header), err
}

func readServerReply(r io.Reader) serverProbeResult {
	invalid := serverProbeResult{State: "incompatible"}
	for skipped := 0; ; skipped++ {
		kind, n, err := readStatusHeader(r)
		if err != nil {
			return probeFailure(err)
		}
		if n < 0 {
			return invalid
		}
		switch kind {
		case 82: // NetModules broadcasts may precede the reply.
			if skipped >= 4 || n < 2 || n > 1024 {
				return invalid
			}
			if _, err := io.CopyN(io.Discard, r, int64(n)); err != nil {
				return probeFailure(err)
			}
		case 0:
			var b [len(populationTag) + 2]byte
			if n != len(b) {
				return invalid
			}
			if _, err := io.ReadFull(r, b[:]); err != nil {
				return probeFailure(err)
			}
			players, capacity := int(b[n-2]), int(b[n-1])
			if string(b[:n-2]) != populationTag || capacity == 0 || players > capacity {
				return invalid
			}
			return serverProbeResult{State: "online", Players: &players, Capacity: &capacity}
		case 2: // Only the exact native localization key proves a full server.
			var b [len(fullReason)]byte
			if n == len(b) {
				if _, err := io.ReadFull(r, b[:]); err == nil && string(b[:]) == fullReason {
					return serverProbeResult{State: "full"}
				}
			}
			return serverProbeResult{State: "rejected"}
		case 37:
			if n != 0 {
				return invalid
			}
			return serverProbeResult{State: "protected"}
		case 251: // Native SyncMods is evidence of reachability, never a population.
			if n < 4 {
				return invalid
			}
			var mods uint32
			if err := binary.Read(r, binary.LittleEndian, &mods); err != nil {
				return probeFailure(err)
			}
			// Two length-prefixed strings, a 20-byte hash and a configuration count.
			if mods > uint32((n-4)/26) {
				return invalid
			}
			if _, err := io.CopyN(io.Discard, r, int64(n-4)); err != nil {
				return probeFailure(err)
			}
			return serverProbeResult{State: "online"}
		default:
			return invalid
		}
	}
}

func readStatusPayload(r io.Reader, limit int) []byte {
	kind, n, err := readStatusHeader(r)
	if err != nil || kind != 0 || n <= 0 || n > limit {
		return nil
	}
	payload := make([]byte, n)
	if _, err := io.ReadFull(r, payload); err != nil {
		return nil
	}
	return payload
}

func readServerDetails(r io.Reader) *serverDetails {
	payload := readStatusPayload(r, maxDetailsBytes)
	details := decodeServerDetails(payload)
	if details != nil {
		var players []serverPlayer
		if details.Match != nil {
			players = details.Match.Players
		}
		// The world follows the roster IDs when present. A server may
		// omit either extension, including on an empty world.
		idSize := len(steamIDsTag) + 8*len(players)
		payload = readStatusPayload(r, max(maxWorldPayload, idSize))
		if len(players) > 0 && len(payload) == idSize && bytes.HasPrefix(payload, []byte(steamIDsTag)) {
			attachSteamIDs(players, payload[len(steamIDsTag):])
			payload = readStatusPayload(r, maxWorldPayload)
		}
	}

	raw, ok := bytes.CutPrefix(payload, []byte(worldNameTag))
	if !ok {
		return details
	}
	body := bytes.NewBuffer(raw)
	if name, ok := readStatusText(body); ok && body.Len() == 0 && strings.TrimSpace(name) != "" {
		if details == nil {
			details = &serverDetails{}
		}
		details.WorldName = name
		// A timestamp only describes the world named in the preceding frame.
		payload = readStatusPayload(r, len(worldTimeTag)+8)
		if stamp, ok := bytes.CutPrefix(payload, []byte(worldTimeTag)); ok && len(stamp) == 8 {
			if ms := int64(binary.LittleEndian.Uint64(stamp)); ms > 0 && ms <= time.Now().UnixMilli() {
				details.WorldGeneratedAt = ms
			}
		}
	}
	return details
}

// IDs are aligned by roster slot, not display name. A duplicate or malformed
// identity invalidates the entire extension, but never the scoreboard.
func attachSteamIDs(players []serverPlayer, data []byte) {
	seen := make(map[uint64]bool, len(players))
	for i := range players {
		id := binary.LittleEndian.Uint64(data[8*i:])
		if id == 0 {
			continue
		}
		if id>>32 != 0x01100001 || uint32(id) == 0 || seen[id] {
			return
		}
		seen[id] = true
	}
	for i := range players {
		players[i].SteamID = binary.LittleEndian.Uint64(data[8*i:])
	}
}

func readStatusText(r *bytes.Buffer) (string, bool) {
	n, err := r.ReadByte()
	b := r.Next(int(n))
	if err != nil || len(b) != int(n) || !utf8.Valid(b) || bytes.IndexFunc(b, unicode.IsControl) >= 0 {
		return "", false
	}
	return string(b), true
}

func validModVersion(version string) bool {
	parts := strings.Split(version, ".")
	if len(parts) < 2 || len(parts) > 4 {
		return false
	}
	for _, part := range parts {
		if len(part) > 1 && part[0] == '0' {
			return false
		}
		if _, err := strconv.ParseUint(part, 10, 31); err != nil {
			return false
		}
	}
	return true
}

var plainStatusText = strings.NewReplacer("[", "(", "]", ")")

func decodeServerDetails(payload []byte) *serverDetails {
	body, ok := bytes.CutPrefix(payload, []byte(detailsTag))
	if !ok || len(payload) > maxDetailsBytes {
		return nil
	}
	r := bytes.NewBuffer(body)
	count, err := r.ReadByte()
	if err != nil || count < 1 || count > 128 {
		return nil
	}
	details := &serverDetails{Mods: make([]serverMod, count)}
	seen := make(map[string]bool, count)
	for i := range details.Mods {
		name, ok := readStatusText(r)
		key := strings.ToUpper(name)
		if !ok || strings.TrimSpace(name) == "" || strings.ContainsAny(name, "[]") || seen[key] {
			return nil
		}
		seen[key] = true
		version, ok := readStatusText(r)
		hash := r.Next(20)
		if !ok || !validModVersion(version) || len(hash) != 20 {
			return nil
		}
		details.Mods[i] = serverMod{Name: name, Version: version, Hash: hex.EncodeToString(hash)}
	}
	if r.Len() == 0 {
		return details
	}

	stage, ok := readStatusText(r)
	if !ok || strings.TrimSpace(stage) == "" {
		return nil
	}
	arena, ok := readStatusText(r)
	var match struct {
		Flags                    byte
		Seconds, Boss, Red, Blue int32
		Players                  byte
	}
	clocks := [...]string{"snapshot", "countdown", "elapsed"}
	if !ok || binary.Read(r, binary.LittleEndian, &match) != nil || int(match.Flags>>2) >= len(clocks) ||
		match.Seconds < -1 || match.Boss < 0 || match.Red < 0 || match.Blue < 0 {
		return nil
	}

	m := &serverMatch{
		StageID: stage, IsPlaying: match.Flags&1 != 0, IsPaused: match.Flags&2 != 0,
		Clock: clocks[match.Flags>>2], Seconds: int(match.Seconds),
		ArenaName: plainStatusText.Replace(arena), BossType: int(match.Boss), RedBossDamage: int(match.Red), BlueBossDamage: int(match.Blue),
		Players: make([]serverPlayer, match.Players),
	}
	for i := range m.Players {
		name, ok := readStatusText(r)
		var row struct {
			Team                   byte
			Kills, Deaths, Assists int32
		}
		if !ok || strings.TrimSpace(name) == "" || binary.Read(r, binary.LittleEndian, &row) != nil ||
			row.Team > 5 || row.Kills < 0 || row.Deaths < 0 || row.Assists < 0 {
			return nil
		}
		m.Players[i] = serverPlayer{Name: plainStatusText.Replace(name), Team: int(row.Team), Kills: int(row.Kills), Deaths: int(row.Deaths), Assists: int(row.Assists)}
	}
	if r.Len() != 0 {
		return nil
	}
	details.Match = m
	return details
}
