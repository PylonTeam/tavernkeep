package gamehost

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/binary"
	"encoding/json"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"resin/tavernkeep/internal/worldgen"
)

// A metadata-only mod. No game binary or real game server is needed.
func fixtureMod(name string) []byte {
	text := func(s string) string { return string([]byte{byte(len(s))}) + s }
	info := text("version") + text("1.0") + text("buildVersion") + text("2026.10.3.1") + text("")
	body := binary.LittleEndian.AppendUint32([]byte(text(name)+text("1.0")), 1)
	body = append(body, text("Info")...)
	for range 2 {
		body = binary.LittleEndian.AppendUint32(body, uint32(len(info)))
	}
	body = append(body, info...)
	digest := sha1.Sum(body)
	header := append([]byte("TMOD"+text("2026.10.3.1")), digest[:]...)
	return append(binary.LittleEndian.AppendUint32(append(header, make([]byte, 256)...), uint32(len(body))), body...)
}

func form(t *testing.T, action, revision string, files map[string][]byte, targets ...string) (string, io.Reader) {
	t.Helper()
	buf := new(bytes.Buffer)
	m := multipart.NewWriter(buf)
	for key, value := range map[string]string{"action": action, "mode": "adventure", "revision": revision} {
		if value != "" {
			if err := m.WriteField(key, value); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, s := range targets {
		if err := m.WriteField("targets", s); err != nil {
			t.Fatal(err)
		}
	}
	for name, b := range files {
		f, err := m.CreateFormFile("files", name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.Write(b); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	return m.FormDataContentType(), buf
}

func TestDeploymentLifecycle(t *testing.T) {
	root := t.TempDir()
	cfg := Config{PackRoot: t.TempDir(), Generator: &worldgen.Host{Dir: root, Executable: filepath.Join(root, "unused")}}
	for i, id := range []string{"adventure-1", "adventure-2", "duels-1"} {
		dir := filepath.Join(root, id, "save")
		w := filepath.Join(dir, "Worlds")
		if err := os.MkdirAll(w, 0700); err != nil {
			t.Fatal(err)
		}
		if i == 1 {
			if err := os.WriteFile(filepath.Join(w, "Adventure_204.wld"), []byte("existing"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		cfg.Servers = append(cfg.Servers, Server{ID: id, Port: 49000 + i, WorldDir: w, AllowGeneration: true,
			Launch: worldgen.Host{Dir: root, Executable: filepath.Join(root, "unused"), Args: []string{"-tmlsavedirectory", dir}}})
	}
	host, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	fake := stub(host)
	// Run the real streaming transport against an isolated loopback listener.
	server := httptest.NewServer(host)
	defer server.Close()
	client := Client{http: &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
	}}}}
	ctx := context.Background()
	send := func(code int, actor, action, revision string, files map[string][]byte, targets ...string) Deployment {
		t.Helper()
		var body io.Reader
		var content string
		if action != "" {
			content, body = form(t, action, revision, files, targets...)
		}
		view, got, err := client.Deploy(ctx, "adventure", actor, content, body)
		if got != code || (err == nil) != (code == 200) {
			t.Fatalf("action %q expected %d, got %d: %v", action, code, got, err)
		}
		return view
	}
	const admin = "76561198000000001"
	const atlas = "AtlasGen_WorldConfig.json"
	initial := map[string][]byte{"PvPAdventure.tmod": fixtureMod("PvPAdventure"), "AtlasGen.tmod": fixtureMod("AtlasGen"), atlas: []byte(`{"General":{"WorldWidth":4586,"WorldHeight":1286}}`)}
	send(503, admin, "", "", nil)
	send(400, admin, "init", "", initial)
	send(409, "", "init", "", map[string][]byte{"AtlasGen.tmod": []byte("bad")})
	host.servers["adventure-1"].pending = true
	send(409, "", "init", "", initial)
	host.servers["adventure-1"].pending = false
	if id, dir, err := assignedPack(cfg.PackRoot, "adventure-1"); err != nil || id != "" || dir != "" {
		t.Fatal("failed import changed legacy startup", id, dir, err)
	}
	a := send(200, "", "init", "", initial)
	if len(a.Servers) != 2 || a.Active.ID == "" || len(a.Active.Mods) != 2 || a.History[0].Actor != "CLI" {
		t.Fatal(a)
	}
	send(409, "", "init", "", initial)
	one, two := cfg.Servers[0], cfg.Servers[1]
	read := one.request("read", Status{})
	before := require(t, host, read)
	if before.AdventureFloor != 205 || before.Atlas == nil || *before.Atlas != (Dimensions{4586, 1286}) {
		t.Fatal(before)
	}
	for _, s := range []Server{one, two} {
		if err = installAssigned(cfg.PackRoot, s, ""); err != nil {
			t.Fatal(err)
		}
	}
	send(400, admin, "stage", a.Revision, map[string][]byte{"../bad.tmod": []byte("bad")})
	send(400, admin, "stage", a.Revision, map[string][]byte{atlas: bytes.Repeat([]byte("x"), 1<<20+1)})
	send(409, admin, "stage", a.Revision, map[string][]byte{atlas: []byte("broken")})
	send(409, admin, "stage", a.Revision, map[string][]byte{atlas: []byte(`{"General":{"WorldWidth":1}}`)})
	send(409, admin, "stage", a.Revision, map[string][]byte{"AtlasGen.tmod": []byte("corrupt")})
	send(409, admin, "stage", a.Revision, map[string][]byte{atlas: initial[atlas]})
	changes := map[string][]byte{atlas: []byte(`{"General":{"WorldWidth":4200,"WorldHeight":1200}}`)}
	b := send(200, admin, "stage", a.Revision, changes)
	if b.Staged == nil || b.Active.ID != a.Active.ID || b.Staged.ID == a.Active.ID || b.Servers[0].Installed.ID != a.Active.ID {
		t.Fatal(b)
	}
	send(409, admin, "deploy", a.Revision, nil, one.ID)
	send(409, admin, "deploy", b.Revision, nil, one.ID, "duels-1")
	send(409, admin, "deploy", b.Revision, nil, one.ID, one.ID)
	host.servers[one.ID].pending = true
	send(409, admin, "deploy", b.Revision, nil, one.ID)
	host.servers[one.ID].pending = false
	c := send(200, admin, "deploy", b.Revision, nil, one.ID)
	if c.Staged != nil || c.Servers[1].Assigned.ID != a.Active.ID || c.Servers[0].Assigned.ID != b.Staged.ID || c.Servers[0].Installed.ID != a.Active.ID || c.History[0].Actor != admin {
		t.Fatal(c)
	}
	if fake.operations() != "" {
		t.Fatal("upload or assignment interrupted a server")
	}
	after := require(t, host, read)
	if after.Revision == before.Revision || after.Atlas.Width != 4200 {
		t.Fatal(after)
	}
	if err = installAssigned(cfg.PackRoot, one, ""); err != nil {
		t.Fatal(err)
	}
	d := send(200, admin, "", "", nil)
	if d.Servers[0].Installed.ID != b.Staged.ID || d.Servers[1].Installed.ID != a.Active.ID {
		t.Fatal(d)
	}
	path := filepath.Join(root, one.ID, "save")
	backups, err := filepath.Glob(filepath.Join(path, ".pylon-backups", "*", "ModConfigs", atlas))
	if err != nil || len(backups) != 1 {
		t.Fatal(backups, err)
	}
	if old, _ := os.ReadFile(backups[0]); !bytes.Equal(old, initial[atlas]) {
		t.Fatal("backup differs")
	}
	e := send(200, admin, "stage", d.Revision, map[string][]byte{atlas: []byte("{}")})
	f := send(200, admin, "discard", e.Revision, nil)
	if f.Staged != nil || f.Active.ID != c.Active.ID {
		t.Fatal(f)
	}
	g := send(200, admin, "deploy", f.Revision, nil, two.ID)
	if g.Servers[1].Assigned.ID != g.Active.ID || g.Servers[1].Installed.ID == g.Active.ID {
		t.Fatal(g)
	}
	// Rejected mutations and package corruption must not change any game files.
	if err = os.WriteFile(filepath.Join(cfg.PackRoot, "adventure", "releases", g.Active.ID, "ModConfigs", atlas), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = installAssigned(cfg.PackRoot, two, ""); err == nil {
		t.Fatal("modified release accepted")
	}
	if data, _ := os.ReadFile(filepath.Join(root, two.ID, "save", "ModConfigs", atlas)); !bytes.Equal(data, initial[atlas]) {
		t.Fatal("modified release installed")
	}
	if files, _ := os.ReadDir(cfg.PackRoot); len(files) != 1 {
		t.Fatal("temporary upload was retained")
	}
	if contents, _ := json.Marshal(g.History); strings.Contains(string(contents), "WorldWidth") {
		t.Fatal("raw file in history")
	}
}
