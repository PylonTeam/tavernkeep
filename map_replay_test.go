package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/gin-gonic/gin"
)

const sampleReplayToken = "dfb1cdc493744269876ed936c628ccf4"
const sampleMapState = `{"at":%d,"world":{"width":2,"height":2,"surface":1},
 "players":[{"name":"Kite","steamId":"76561198000000001","x":1,"y":1,"team":1,"life":50,"maxLife":100,
 "look":{"direction":1,"head":2,"shirtColor":4294967295,"spiritAnimal":"wolf","extra":"private"},"extra":"private"}],
 "markers":[],"outlines":[],"chat":[{"text":"private"}],"logs":"private"}`

func TestUpgradeSingleObjectReplay(t *testing.T) {
	conn, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetMaxOpenConns(1)
	if _, err = conn.Exec("CREATE TABLE match_map_replay(match_id INTEGER PRIMARY KEY, available_at INTEGER); INSERT INTO match_map_replay VALUES (9, 123)"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := ensureReplayPartCount(conn); err != nil {
			t.Fatal(err)
		}
	}
	var count, available int
	if err := conn.QueryRow("SELECT part_count, available_at FROM match_map_replay WHERE match_id=9").Scan(&count, &available); err != nil || count != 1 || available != 123 {
		t.Fatal(count, available, err)
	}
}

type decodedReplay struct {
	replayIndex
	Frames []replayFrame `json:"frames"`
}

func decodeReplay(t testing.TB, data []byte) decodedReplay {
	t.Helper()
	z, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	b, err := io.ReadAll(z)
	if err != nil || bytes.Contains(b, []byte(`"private"`)) || bytes.Contains(b, []byte(`"chat":`)) || bytes.Contains(b, []byte(sampleReplayToken)) {
		t.Fatal("corrupt archive or unrelated fields")
	}
	var recording decodedReplay
	if err := json.Unmarshal(b, &recording); err != nil {
		t.Fatal(err)
	}
	return recording
}

func TestRecordMapReplay(t *testing.T) {
	host := OfficialIdentity{Fingerprint: "fixture"}
	store := replayStore{active: map[mapReplayKey]*mapRecording{}}
	server := &liveServer{updated: make(chan struct{})}
	server.replaceWorld(make([]byte, 8), nil)
	start := time.Unix(10000, 0)
	add := func(after time.Duration, first bool, changes ...int) {
		t.Helper()
		u := liveUpdate{State: json.RawMessage(fmt.Sprintf(sampleMapState, start.Add(after).UnixMilli())), Tiles: changes}
		if server.apply(u) != 204 {
			t.Fatal("state rejected")
		}
		store.capture(host, sampleReplayToken, first, server, u)
	}
	// Lobby countdown is not part of gameplay. Idle servers can take 3 seconds
	// to send the first state. All subsequent positions keep their game time.
	add(3*time.Second, true, 0, 500)
	add(3500*time.Millisecond, false, 2, 6)
	server.replaceWorld([]byte{1, 0, 1, 0, 1, 0, 1, 0}, nil)
	add(4*time.Second, false)
	add(4800*time.Millisecond, false, 3, 7)
	end := start.Add(5 * time.Second)
	if store.finish(OfficialIdentity{Fingerprint: "another"}, sampleReplayToken, start, end) != nil ||
		store.finish(host, strings.Repeat("0", 32), start, end) != nil {
		t.Fatal("wrong owner or match received a replay")
	}
	m := store.finish(host, sampleReplayToken, start, end)
	if m == nil || len(m.parts) != 2 || m.Duration != 5000 || m.Starts[0] != 0 || m.Starts[1] != 4000 {
		t.Fatal("bad part index")
	}
	decode := func(i int) decodedReplay {
		t.Helper()
		data, err := m.encode(i)
		if err != nil {
			t.Fatal(err)
		}
		recording := decodeReplay(t, data)
		if recording.Duration != 5000 || recording.Frames[0].At != recording.Starts[i] || len(recording.Frames[0].Checkpoint) == 0 || len(recording.Frames[0].Tiles) > 0 {
			t.Fatal("bad part start")
		}
		if p := recording.Frames[0].Players[0]; p.SteamID != "76561198000000001" || p.Look == nil || p.Look.ShirtColor != 4294967295 || p.Look.SpiritAnimal != "wolf" {
			t.Fatal("missing identity or outfit")
		}
		if p := recording.Frames[1].Players[0]; p.LookRef != 1 || p.Look != nil {
			t.Fatal("appearance dictionary not local to part")
		}
		return recording
	}
	f := decode(0).Frames
	tiles, err := readLiveTiles(bytes.NewReader(f[0].Checkpoint), 8)
	if err != nil || !bytes.Equal(tiles, []byte{244, 1, 0, 0, 0, 0, 0, 0}) || f[1].At != 3500 || len(f[1].Tiles) != 2 || f[1].Tiles[1] != 6 {
		t.Fatal("missing first-frame changes or later delta")
	}
	f = decode(1).Frames
	if len(f) != 3 || f[1].At != 4800 || len(f[1].Tiles) != 2 || f[1].Tiles[1] != 7 || f[2].At != 5000 || len(f[2].Tiles) != 0 {
		t.Fatal("missing final frame or repeated tile edit")
	}
	if store.finish(host, sampleReplayToken, start, end) != nil {
		t.Fatal("reused a completed recording")
	}

	// A very short round can fit between uploads. If its only sample is
	// stamped at the finish, the player should still see both endpoints.
	add(500*time.Millisecond, true)
	short := store.finish(host, sampleReplayToken, start, start.Add(500*time.Millisecond))
	if short == nil || len(short.parts[0].times) != 2 || short.parts[0].times[0] != 0 || short.parts[0].times[1] != 500 {
		t.Fatal("missing short round endpoints")
	}
}

func TestMapReplayWeaponTiming(t *testing.T) {
	host := OfficialIdentity{Fingerprint: "duel"}
	store := replayStore{active: map[mapReplayKey]*mapRecording{}}
	s := &liveServer{updated: make(chan struct{})}
	start := time.Unix(10000, 0)
	s.replaceWorld(make([]byte, 8), nil)
	for i := range 4 {
		if i == 2 {
			s.replaceWorld(make([]byte, 8), nil)
		}
		body := fmt.Sprintf(sampleMapState, start.UnixMilli()+int64(i*500))
		if i != 0 {
			uses := `"motion":"jump","attacks":[{"item":65,"style":"swing","angle":0,"direction":1,"durationMs":125,"offsetMs":-450,"inventory":"private"},{"item":98,"style":"shoot","angle":-2.85,"direction":-1,"durationMs":300,"offsetMs":-75}],`
			body = strings.Replace(body, `"life":`, uses+`"life":`, 1)
		}
		u := liveUpdate{State: json.RawMessage(body)}
		if s.apply(u) != 204 {
			t.Fatal("update rejected")
		}
		store.capture(host, sampleReplayToken, i == 0, s, u)
	}
	m := store.finish(host, sampleReplayToken, start, start.Add(2*time.Second))
	if m == nil || len(m.parts) != 2 {
		t.Fatal("missing part boundary")
	}
	for i := range m.parts {
		data, err := m.encode(i)
		if err != nil {
			t.Fatal(err)
		}
		frames := decodeReplay(t, data).Frames
		if len(frames) != 2+i {
			t.Fatal("unexpected frame count", len(frames))
		}
		for j, f := range frames {
			p := f.Players[0]
			if (j == 0) != (p.Look != nil) || j != 0 && p.LookRef != 1 {
				t.Fatal("pose changed look dictionary")
			}
			if f.At == 0 || f.At == 2000 {
				if len(p.Attacks) != 0 {
					t.Fatal("legacy or synthetic frame repeated an attack")
				}
				continue
			}
			if p.Motion != "jump" || len(p.Attacks) != 2 ||
				p.Attacks[0] != (replayAttack{65, -450, 125, 1, 0, "swing"}) ||
				p.Attacks[1] != (replayAttack{98, -75, 300, -1, -2.85, "shoot"}) {
				t.Fatalf("bad poses at %d: %+v", f.At, p)
			}
		}
	}
}

func TestMapReplayLimitsOptionalAttacks(t *testing.T) {
	const use = `{"item":65,"style":"thrust","angle":0,"direction":1,"durationMs":125,"offsetMs":0}`
	for _, bad := range []string{`"item":0`, `"item":65536`, `"style":"private"`, `"angle":-4`, `"angle":null`, `"direction":2`, `"durationMs":3001`, `"durationMs":0`, `"offsetMs":1`, `"offsetMs":-3001`, `"offsetMs":"later"`} {
		var fields map[string]any
		if err := json.Unmarshal([]byte(use), &fields); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte("{"+bad+"}"), &fields); err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(fields)
		var got replayAttacks
		if err := json.Unmarshal([]byte("["+string(raw)+","+use+"]"), &got); err != nil || len(got) != 1 || got[0].Item != 65 {
			t.Fatal(bad, got, err)
		}
	}
	var got replayAttacks
	if err := json.Unmarshal([]byte("["+strings.Repeat(use+",", 20)+use+"]"), &got); err != nil || len(got) != 16 {
		t.Fatal(err, len(got))
	}
}

func TestMapReplayRejectsMismatchedWorld(t *testing.T) {
	host := OfficialIdentity{Fingerprint: "fixture"}
	start := time.Unix(100, 0)
	for _, tc := range []struct {
		name  string
		tiles int
		state string
	}{
		{"wrong tile count", 6, sampleMapState},
		{"same tile count, different shape", 4, strings.Replace(sampleMapState, `"width":2,"height":2`, `"width":4,"height":1`, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := replayStore{active: map[mapReplayKey]*mapRecording{}}
			s := &liveServer{}
			sample := func(second int, first bool, count int, state string) {
				s.replaceWorld(make([]byte, count*2), nil)
				u := liveUpdate{State: []byte(fmt.Sprintf(state, start.UnixMilli()+int64(second)*1000))}
				store.capture(host, sampleReplayToken, first, s, u)
			}
			sample(0, true, 4, sampleMapState)
			sample(1, false, tc.tiles, tc.state)
			sample(2, true, 4, sampleMapState)
			if store.finish(host, sampleReplayToken, start, start.Add(3*time.Second)) != nil {
				t.Fatal("resumed an invalid recording at a later checkpoint")
			}
		})
	}
}

func TestInterruptedMapNotAdvertised(t *testing.T) {
	host := OfficialIdentity{Fingerprint: "test"}
	server := &liveServer{tiles: make([]byte, 8)}
	start := time.Unix(10, 0)
	for _, tc := range []struct {
		name  string
		first bool
		at    []int
		end   int
	}{
		{"restart without initial frame", false, []int{1, 2, 3}, 4},
		{"first packet far into match", true, []int{90, 91}, 92},
		{"missing end", true, []int{1, 2}, 180},
		{"out-of-order time", true, []int{1, 3, 2}, 4},
		{"outage", true, []int{1, 2, 70, 71}, 72},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := replayStore{active: map[mapReplayKey]*mapRecording{}}
			for i, at := range tc.at {
				u := liveUpdate{State: json.RawMessage(fmt.Sprintf(sampleMapState, start.Add(time.Duration(at)*time.Second).UnixMilli()))}
				store.capture(host, sampleReplayToken, i == 0 && tc.first, server, u)
			}
			if store.finish(host, sampleReplayToken, start, start.Add(time.Duration(tc.end)*time.Second)) != nil {
				t.Fatal("published incomplete recording")
			}
		})
	}
}

// In the regular suite cover all 195 minutes and every boundary. The benchmark
// additionally runs all 23,400 uploads against a large 8400×2400 terrain.
func TestLongMapReplay(t *testing.T) { checkLongMapReplay(t, 20*time.Second, 32, 12) }
func BenchmarkFullMapReplay(b *testing.B) {
	for i := 0; i < b.N; i++ {
		checkLongMapReplay(b, 500*time.Millisecond, 8400, 2400)
	}
}

func checkLongMapReplay(t testing.TB, interval time.Duration, width, height int) {
	t.Helper()
	const duration = 195 * time.Minute
	store := replayStore{active: map[mapReplayKey]*mapRecording{}}
	host := OfficialIdentity{Fingerprint: "fixture"}
	s := &liveServer{tiles: make([]byte, width*height*2), updated: make(chan struct{})}
	// Mostly uniform stone with scattered tile clusters.
	var seed uint32 = 7919
	for i := 0; i < len(s.tiles); i += 2 {
		seed = seed*1664525 + 1013904223
		s.tiles[i+1] = 16
		if seed%15 == 0 {
			s.tiles[i] = byte(seed >> 24)
		}
	}
	sample := map[string]any{}
	if err := json.Unmarshal([]byte(fmt.Sprintf(sampleMapState, 1)), &sample); err != nil {
		t.Fatal(err)
	}
	var players, markers []map[string]any
	for i := 0; i < 32; i++ {
		p := map[string]any{"name": fmt.Sprintf("ExamplePlayer%d", i), "steamId": fmt.Sprint(76561198000000001 + i), "x": float64(i) + 0.75, "y": 1.25, "life": 350, "maxLife": 400, "team": i%2 + 1,
			"look": replayLook{Direction: 1, Hair: i, ShirtColor: 4294967295, Accessories: [][3]int{{1, 2, 3}, {4, 5, 6}}}}
		players = append(players, p)
		markers = append(markers, map[string]any{"kind": "bed", "name": p["name"], "x": i, "y": 1, "team": 1, "type": 1})
	}
	sample["world"], sample["players"], sample["markers"] = replayWorld{width, height, 1}, players, markers
	start := time.Unix(100000, 0)
	count := 0
	for at := time.Duration(0); at < duration; at += interval {
		sample["at"] = start.Add(at).UnixMilli()
		for i, player := range players {
			player["x"] = float64((i*149+count)%width) + 0.75
			player["y"] = float64((i*93+count/3)%height) + 0.25
			player["life"] = 400 - (i+count)%170
		}
		body, err := json.Marshal(sample)
		if err != nil {
			t.Fatal(err)
		}
		u := liveUpdate{State: body, Tiles: []int{0, count % 65536}}
		if s.apply(u) != 204 {
			t.Fatal("frame rejected")
		}
		store.capture(host, sampleReplayToken, count == 0, s, u)
		count++
	}
	m := store.finish(host, sampleReplayToken, start, start.Add(duration))
	if m == nil || len(m.parts) != 13 || m.Duration != duration.Milliseconds() {
		t.Fatal("missing or incomplete long recording")
	}
	var seen, size int
	for i := range m.parts {
		data, err := m.encode(i)
		if err != nil {
			t.Fatal(err)
		}
		size += len(data)
		part := decodeReplay(t, data)
		if part.Starts[i] != part.Frames[0].At || part.Frames[0].At != int64(i)*mapPartDuration.Milliseconds() {
			t.Fatal("wrong seek index")
		}
		base, err := readLiveTiles(bytes.NewReader(part.Frames[0].Checkpoint), maxLiveTileBytes)
		if err != nil || len(base) != len(s.tiles) || int(base[0])+int(base[1])*256 != seen%65536 {
			t.Fatal("checkpoint lost terrain")
		}
		for j, f := range part.Frames {
			if f.At == duration.Milliseconds() {
				continue
			}
			if len(f.Players) != 32 || f.Players[0].X != float64(seen%width)+0.75 || f.At != int64(seen)*interval.Milliseconds() || (j > 0 && (len(f.Tiles) != 2 || f.Tiles[1] != seen%65536)) {
				t.Fatal("missing frame or tile delta")
			}
			seen++
		}
		if i == len(m.parts)-1 && part.Frames[len(part.Frames)-1].At != m.Duration {
			t.Fatal("incorrect duration")
		}
	}
	if seen != count {
		t.Fatal("dropped samples")
	}
	t.Logf("195 min, 32 players, %d frames, %d parts, %.1f MiB compressed", seen, len(m.parts), float64(size)/(1<<20))
}

func TestOfficialMapReplayThroughHistory(t *testing.T) {
	conn := arenasTestDB(t)
	seedArenasTestDefinitions(t, conn)
	arenasTestExec(t, conn, "INSERT INTO official(name,key) VALUES ('Test host','sample-key')")
	var reads atomic.Int32
	var objects sync.Map
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PUT" {
			data, err := io.ReadAll(r.Body)
			if err != nil || r.Header.Get("X-Amz-Acl") != "private" {
				t.Error("could not save private object")
			}
			objects.Store(r.URL.Path, data)
			return
		}
		reads.Add(1)
		data, ok := objects.Load(r.URL.Path)
		if !ok {
			t.Error("unexpected object")
			w.WriteHeader(404)
			return
		}
		w.Write(data.([]byte))
	}))
	t.Cleanup(storage.Close)
	client, bucket := s3Client, s3ReplayBucket
	t.Cleanup(func() { s3Client, s3ReplayBucket = client, bucket })
	s3ReplayBucket = "test"
	s3Client = s3.New(s3.Options{Region: "us-east-1", BaseEndpoint: aws.String(storage.URL), Credentials: credentials.NewStaticCredentialsProvider("access", "secret", ""), Retryer: aws.NopRetryer{}, UsePathStyle: true})
	startTestReplayQueue(t)
	live := newLiveFeed()
	router := gin.New()
	router.PUT("/live/v1", officialAuthHandler, live.putState)
	router.PUT("/live/v1/world", officialAuthHandler, live.putWorld)
	router.POST("/match/:v", requireVersionHandler, officialAuthHandler, recordMatchHandler)
	router.GET("/admin/map-replays/:id", adminMapReplayHandler)
	router.GET("/match/:v", corsPublic, requireVersionHandler, getMatchHandler)
	key := "sample-key"
	request := func(method, path string, body []byte, want int) []byte {
		t.Helper()
		out := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		if method != "GET" {
			req.Header.Set("Authorization", "Bearer "+key)
			req.Header.Set("Content-Type", "application/json")
		}
		router.ServeHTTP(out, req)
		if out.Code != want {
			t.Fatalf("%s %s: %d, want %d", method, path, out.Code, want)
		}
		if method == "GET" && strings.HasPrefix(path, "/admin/map-replays") && want == 200 && out.Header().Get("Content-Encoding") != "gzip" {
			t.Fatal("missing content encoding")
		}
		return out.Body.Bytes()
	}
	start := time.Date(2026, 1, 1, 10, 0, 0, 250000000, time.UTC)
	port := fmt.Sprintf("?port=%d", communityServers[0].Port)
	world := func() {
		var buf bytes.Buffer
		z := gzip.NewWriter(&buf)
		z.Write(make([]byte, 8))
		z.Close()
		request("PUT", "/live/v1/world"+port, buf.Bytes(), 204)
	}
	send := func(ms int, first bool) {
		payload := fmt.Sprintf(`{"state":%s,"tiles":[1,%d],"mapReplayStart":%t,"mapReplayToken":"%s"}`,
			fmt.Sprintf(sampleMapState, start.UnixMilli()+int64(ms)), ms, first, sampleReplayToken)
		request("PUT", "/live/v1"+port, []byte(payload), 204)
	}
	world()
	send(400, true)
	send(900, false)
	if bytes.Contains(live[communityServers[0].ID].state, []byte(sampleReplayToken)) {
		t.Fatal("token entered the live feed")
	}
	before := time.Now()
	// A restored Adventure backup reaches the API before the original
	// report. Only the latter has the playing session's private map GUID.
	backup := fmt.Sprintf(`{"start":"2026-01-01T10:00:00.250Z","end":"2026-01-01T10:00:02.250Z","gameMode":"pvpa",
 "players":{"%d":{"name":"Fixture","team":1,"reward":3}},"metrics":{"assists_tracked":"true"},"teams":[null,{}]}`, arenasTestPlayer)
	request("POST", "/match/v1", []byte(backup), 201)
	key = "rotated-key"
	arenasTestExec(t, conn, "UPDATE official SET key=? WHERE key='sample-key'", key)
	body := backup[:len(backup)-1] + `,"mapReplayToken":"` + sampleReplayToken + `"}`
	response := request("POST", "/match/v1", []byte(body), 200)
	if bytes.Contains(response, []byte(sampleReplayToken)) {
		t.Fatal("exposed match correlation")
	}
	// The final world reset and sample were already on their way when the
	// match report committed. They must be present in the published file.
	world()
	send(1700, false)
	var available int64
	deadline := time.Now().Add(12 * time.Second)
	for {
		err := conn.QueryRow("SELECT available_at FROM match_map_replay WHERE match_id=1").Scan(&available)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("recording was never published")
		}
		time.Sleep(40 * time.Millisecond)
	}
	if time.Unix(available, 0).Before(before.Add(spectatorDelay)) {
		t.Fatal("missing spectator delay")
	}
	checkList := func(ready bool) {
		t.Helper()
		list, err := loadMatches(context.Background(), nil, nil)
		if err != nil || len(list) != 1 || list[0].HasMapReplay != ready {
			t.Fatalf("wrong availability: %v", err)
		}
	}
	checkList(false)
	request("GET", "/admin/map-replays/-1", nil, 400)
	request("GET", "/admin/map-replays/1", nil, 404)
	request("GET", "/admin/map-replays/1?part=1", nil, 404)
	if reads.Load() != 0 {
		t.Fatal("unreleased part fetched")
	}
	arenasTestExec(t, conn, "UPDATE match_map_replay SET available_at=0")
	checkList(true)
	request("GET", "/admin/map-replays/1?part=-1", nil, 400)
	request("GET", "/admin/map-replays/1?part=2", nil, 404)
	first := decodeReplay(t, request("GET", "/admin/map-replays/1", nil, 200))
	final := decodeReplay(t, request("GET", "/admin/map-replays/1?part=1", nil, 200))
	if len(first.Starts) != 2 || first.Starts[1] != 1700 || first.Duration != 2000 || first.Frames[0].At != 0 || final.Frames[0].At != 1700 || final.Frames[1].At != 2000 || reads.Load() != 2 {
		t.Fatal("incomplete replay")
	}
}
