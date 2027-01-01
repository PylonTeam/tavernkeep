package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

// Mirrors the byte layout in Pylon's TerrariaServerProbeTests.cs.
const (
	probeVersion = "tModLoader v2026.10.3.1!2026.10.3"
	probeAccount = 76561198234567890
	// Shared with Pylon's TerrariaServerProbeTests.cs.
	probeWorldTime = "\x17\x00\x00PylonStatus\x06\x7b\x68\xe5\xcf\x8b\x01\x00\x00"
)

func statusFrame(kind byte, payload []byte) []byte {
	frame := binary.LittleEndian.AppendUint16(nil, uint16(3+len(payload)))
	frame = append(frame, kind)
	return append(frame, payload...)
}

func statusCounts(n, capacity byte) []byte {
	return statusFrame(0, append([]byte("PylonStatus\x01"), n, capacity))
}

func statusManifest() []byte {
	data := []byte("PylonStatus\x02\x02\x05Pylon\x051.4.4")
	data = append(data, bytes.Repeat([]byte{0xaa}, 20)...)
	data = append(data, "\x05Duels\x050.2.1"...)
	return append(data, bytes.Repeat([]byte{0xbb}, 20)...)
}

func statusRoster() []byte {
	data := append(statusManifest(), "\x07playing\x08[Jungle]\x09"...)
	for _, v := range []uint32{713, 262, 9371, 7731} {
		data = binary.LittleEndian.AppendUint32(data, v)
	}
	data = append(data, 3)
	for i, name := range []string{"Same", "Rún", "Same"} {
		data = append(data, byte(len(name)))
		data = append(data, name...)
		data = append(data, byte(i))
		for _, v := range []uint32{2, 4, uint32(i)} {
			data = binary.LittleEndian.AppendUint32(data, v)
		}
	}
	return data
}

func statusIdentities(ids ...uint64) []byte {
	payload := []byte("PylonStatus\x04")
	for _, id := range ids {
		payload = binary.LittleEndian.AppendUint64(payload, id)
	}
	return statusFrame(0, payload)
}

func statusWorld(name string) []byte {
	payload := append([]byte("PylonStatus\x05"), byte(len(name)))
	return statusFrame(0, append(payload, name...))
}

func TestProbeWorldName(t *testing.T) {
	// This exact frame is also asserted in TerrariaServerProbeTests.cs.
	world := []byte("\x19\x00\x00PylonStatus\x05\x09Düels_42")
	for _, before := range [][]byte{nil, statusFrame(0, statusManifest()), statusFrame(0, statusRoster())} {
		reply := iotest.OneByteReader(bytes.NewReader(append(before, world...)))
		d := readServerDetails(reply)
		if d == nil || d.WorldName != "Düels_42" {
			t.Fatalf("world missing after %d bytes: %+v", len(before), d)
		}
	}

	roster := statusFrame(0, statusRoster())
	prefix := append(roster, statusIdentities(probeAccount, 0, probeAccount+1)...)
	for _, invalid := range [][]byte{
		nil, world[:len(world)-1], statusWorld(""), statusWorld("  "), statusWorld("a\rb"),
		statusWorld("bad\xff"), statusWorld(strings.Repeat("x", 256)),
		statusFrame(0, []byte("PylonStatus\x05\x02abc")), statusFrame(0, []byte("PylonStatus\x03\x03abc")),
	} {
		d := readServerDetails(bytes.NewReader(append(prefix, invalid...)))
		if d == nil || d.WorldName != "" || d.Match == nil || d.Match.Players[0].SteamID != probeAccount {
			t.Fatalf("malformed world affected earlier frames: %+v", d)
		}
	}
}

func TestProbeWorldGeneration(t *testing.T) {
	world := statusWorld("Arenas")
	if d := readServerDetails(bytes.NewReader([]byte(probeWorldTime))); d != nil {
		t.Fatal("timestamp without a world")
	}
	for _, stamp := range []string{
		probeWorldTime, "", probeWorldTime[:22], "\x17\x00\x00PylonStatus\x07abcdefgh",
		"\x17\x00\x00PylonStatus\x06" + strings.Repeat("\xff", 8),
		"\x17\x00\x00PylonStatus\x06" + strings.Repeat("\x7f", 8),
	} {
		d := readServerDetails(iotest.OneByteReader(bytes.NewReader(append(world, stamp...))))
		var want int64
		if stamp == probeWorldTime {
			want = 1700000000123
		}
		if d == nil || d.WorldName != "Arenas" || d.WorldGeneratedAt != want {
			t.Fatalf("timestamp %x: %+v", stamp, d)
		}
	}
}

func TestProbeServer(t *testing.T) {
	// Check the whole wire exchange, including the total packet length and the
	// 7-bit UTF-8 byte length. No mod synchronization or login follows the hello.
	for _, version := range []string{probeVersion, strings.Repeat("ø", 65)} {
		t.Run(version[:4], func(t *testing.T) {
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			result := make(chan serverProbeResult, 1)
			go func() { result <- probeServer(t.Context(), l.Addr().String(), version) }()
			conn, err := l.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			conn.SetDeadline(time.Now().Add(3 * time.Second))
			length := []byte{byte(len(version))}
			if version != probeVersion {
				length = []byte{0x82, 1}
			}
			wantHello := statusFrame(1, append(length, version+"PylonStatus\x01"...))
			got := make([]byte, len(wantHello))
			if _, err := io.ReadFull(conn, got); err != nil || !bytes.Equal(got, wantHello) {
				t.Fatalf("hello=%x, want %x, err %v", got, wantHello, err)
			}
			for _, frame := range [][]byte{{7, 0, 82, 1, 0, 0, 0}, statusCounts(4, 16), statusFrame(0, statusRoster()), statusIdentities(probeAccount, 0, probeAccount+1)} {
				if _, err := conn.Write(frame); err != nil {
					t.Fatal(err)
				}
			}
			p := <-result
			if p.State != "online" || p.Players == nil || *p.Players != 4 || p.Capacity == nil || *p.Capacity != 16 || p.ResponseMS == nil || *p.ResponseMS < 0 || p.Details == nil {
				t.Fatalf("reply = %+v", p)
			}
			want := &serverDetails{
				Mods: []serverMod{{Name: "Pylon", Version: "1.4.4", Hash: strings.Repeat("aa", 20)}, {Name: "Duels", Version: "0.2.1", Hash: strings.Repeat("bb", 20)}},
				Match: &serverMatch{StageID: "playing", IsPlaying: true, Clock: "elapsed", Seconds: 713, ArenaName: "(Jungle)", BossType: 262, RedBossDamage: 9371, BlueBossDamage: 7731, Players: []serverPlayer{
					{Name: "Same", Kills: 2, Deaths: 4, SteamID: probeAccount},
					{Name: "Rún", Team: 1, Kills: 2, Deaths: 4, Assists: 1},
					{Name: "Same", Team: 2, Kills: 2, Deaths: 4, Assists: 2, SteamID: probeAccount + 1},
				}},
			}
			if !reflect.DeepEqual(p.Details, want) {
				t.Fatalf("details=%+v, match=%+v", p.Details, p.Details.Match)
			}
			b, err := json.Marshal(p.Details.Match)
			if err != nil || !bytes.Contains(b, []byte(`"steamId":"76561198234567890"`)) || bytes.Count(b, []byte("steamId")) != 2 {
				t.Fatalf("identity JSON=%s, err=%v", b, err)
			}
			if n, err := conn.Read(got); n != 0 || err != io.EOF {
				t.Fatalf("unexpected traffic after response, n=%d err=%v", n, err)
			}
		})
	}
}

func TestServerReply(t *testing.T) {
	early := []byte{7, 0, 82, 1, 0, 0, 0}
	full := []byte("\x16\x00\x02\x02\x10CLI.ServerIsFull\x00")
	for _, tc := range []struct {
		name  string
		reply []byte
		state string
	}{
		{"protected", []byte{3, 0, 37}, "protected"},
		{"early full", append(early, full...), "full"},
		{"truncated reason", full[:len(full)-1], "rejected"},
		{"rejected", statusFrame(2, []byte("server full")), "rejected"},
		{"native tML", []byte{7, 0, 251, 0, 0, 0, 0}, "online"},
		{"native mod", statusFrame(251, append([]byte{1, 0, 0, 0}, make([]byte, 26)...)), "online"},
		{"impossible mod count", []byte{7, 0, 251, 1, 0, 0, 0}, "incompatible"},
		{"early flood", append(bytes.Repeat(early, 5), statusCounts(0, 16)...), "incompatible"},
		{"early oversize", []byte{4, 4, 82}, "incompatible"},
		{"early too short", []byte{4, 0, 82, 0}, "incompatible"},
		{"unknown", []byte{3, 0, 99}, "incompatible"},
		{"bad length", []byte{2, 0, 0}, "incompatible"},
		{"wrong tag", statusFrame(0, []byte("PylonStatus\x02\x01\x10")), "incompatible"},
		{"zero capacity", statusCounts(0, 0), "incompatible"},
		{"over capacity", statusCounts(17, 16), "incompatible"},
		{"truncated", statusCounts(7, 16)[:16], "incompatible"},
		{"closed", nil, "unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := readServerReply(iotest.OneByteReader(bytes.NewReader(tc.reply)))
			if got.State != tc.state || got.Players != nil || got.Capacity != nil {
				t.Fatalf("got %+v, want %s without counts", got, tc.state)
			}
		})
	}
	for _, n := range []byte{0, 16, 255} {
		wire := append(bytes.Repeat(early, 4), statusCounts(n, 255)...)
		got := readServerReply(iotest.OneByteReader(bytes.NewReader(wire)))
		if got.State != "online" || got.Players == nil || *got.Players != int(n) || got.Capacity == nil || *got.Capacity != 255 {
			t.Fatalf("count %d: %+v", n, got)
		}
	}
}

func TestProbeTimeoutAndOptionalFallback(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply []byte
		want  string
	}{
		{"no response", nil, "timeout"},
		{"legacy", statusCounts(0, 16), "online"},
		{"incomplete", append(statusCounts(0, 16), 100, 0, 0, 1), "online"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			result := make(chan serverProbeResult, 1)
			go func() { result <- probeServer(ctx, l.Addr().String(), probeVersion) }()
			conn, err := l.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			conn.SetDeadline(time.Now().Add(2 * time.Second))
			if _, err := io.CopyN(io.Discard, conn, int64(4+len(probeVersion)+len(populationTag))); err != nil {
				t.Fatal(err)
			}
			if _, err := conn.Write(tc.reply); err != nil {
				t.Fatal(err)
			}
			p := <-result
			if p.State != tc.want || p.Details != nil {
				t.Fatalf("probe result: %+v", p)
			}
			if tc.want == "online" && (p.Players == nil || *p.Players != 0 || p.ResponseMS == nil || ctx.Err() != nil) {
				t.Fatalf("legacy response lost or slow: %+v", p)
			}
		})
	}
}

func TestProbeOptionalDetails(t *testing.T) {
	roster := statusFrame(0, statusRoster())
	manifest := statusManifest()
	for n := 0; n < len(roster); n++ {
		if d := readServerDetails(bytes.NewReader(roster[:n])); d != nil {
			t.Fatalf("truncated frame length %d accepted", n)
		}
	}
	if d := readServerDetails(bytes.NewReader(statusFrame(0, manifest))); d == nil || d.Match != nil || len(d.Mods) != 2 {
		t.Fatalf("mod-only reply: %+v", d)
	}
	// Same-length replacements preserve framing and isolate the field under test.
	for _, tc := range [][2]string{{"Duels", "pylon"}, {"Duels", "[mod]"}, {"1.4.4", "01.04"}, {"1.4.4", "1.x.4"}, {"Same", "Bad\n"}, {"Same", "Bad\xff"}, {"playing", "       "}, {"[Jungle]\x09", "[Jungle]\x0c"}} {
		data := bytes.Replace(statusRoster(), []byte(tc[0]), []byte(tc[1]), 1)
		if decodeServerDetails(data) != nil {
			t.Fatalf("accepted invalid field %q", tc[1])
		}
	}
	for _, raw := range [][]byte{append(statusRoster(), 0), []byte("PylonStatus\x02\x81"), bytes.Repeat([]byte{0}, maxDetailsBytes+1)} {
		if readServerDetails(bytes.NewReader(statusFrame(0, raw))) != nil {
			t.Fatal("malformed details accepted")
		}
	}
	for _, clock := range []struct {
		flag byte
		name string
	}{{3, "snapshot"}, {5, "countdown"}, {9, "elapsed"}} {
		data := statusRoster()
		data[len(manifest)+8+9] = clock.flag
		d := decodeServerDetails(data)
		if d == nil || d.Match.Clock != clock.name || d.Match.IsPaused != (clock.flag == 3) {
			t.Fatalf("clock %s lost", clock.name)
		}
	}
	good := statusIdentities(probeAccount, 0, probeAccount+1)
	badTag := bytes.Clone(good)
	badTag[14] = 3
	for _, ids := range [][]byte{nil, good[:len(good)-1], badTag, statusIdentities(probeAccount), statusIdentities(probeAccount, 0, probeAccount), statusIdentities(probeAccount, 0, 1), statusIdentities(probeAccount, 0, 0x0110000100000000)} {
		d := readServerDetails(iotest.OneByteReader(bytes.NewReader(append(roster, ids...))))
		if d == nil || d.Match == nil || len(d.Match.Players) != 3 {
			t.Fatal("invalid extension removed roster")
		}
		for _, p := range d.Match.Players {
			if p.SteamID != 0 {
				t.Fatal("partially accepted invalid identities")
			}
		}
	}
}
