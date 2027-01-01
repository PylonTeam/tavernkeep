package gamehost

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"resin/tavernkeep/internal/packs"
	"resin/tavernkeep/internal/worldgen"
)

func TestReleaseModeMods(t *testing.T) {
	for _, tc := range []struct {
		mode    string
		mods    []string
		wantErr string
	}{
		{"arenas", []string{"PvPArenas"}, ""},
		{"duels", []string{"Duels", "Pylon"}, ""},
		{"adventure", []string{"PvPAdventure"}, "missing required mod AtlasGen"},
		{"adventure", []string{"AtlasGen"}, "missing required mod PvPAdventure"},
		{"arenas", []string{"Pylon"}, "missing required mod PvPArenas"},
		{"duels", []string{"Pylon"}, "missing required mod Duels"},
		{"duels", []string{"Duels", "PvPArenas"}, "PvPArenas belongs to a different gamemode"},
		{"arenas", []string{"PvPArenas", "PvPAdventure"}, "PvPAdventure belongs to a different gamemode"},
	} {
		t.Run(tc.mode+"/"+strings.Join(tc.mods, "+"), func(t *testing.T) {
			base, upload := t.TempDir(), t.TempDir()
			if err := os.Mkdir(filepath.Join(base, "Mods"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(base, "Mods", "enabled.json"), []byte("[]"), 0600); err != nil {
				t.Fatal(err)
			}
			for _, name := range tc.mods {
				if err := os.WriteFile(filepath.Join(upload, name+".tmod"), fixtureMod(name), 0600); err != nil {
					t.Fatal(err)
				}
			}
			_, err := publish(t.TempDir(), base, change{mode: tc.mode, upload: upload})
			if (err == nil) != (tc.wantErr == "") || err != nil && err.Error() != tc.wantErr {
				t.Fatalf("publish returned %v, want %q", err, tc.wantErr)
			}
		})
	}
}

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

func form(t *testing.T, action, revision string, files map[string][]byte, fields map[string]string) (string, io.Reader) {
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
	for key, value := range fields {
		if err := m.WriteField(key, value); err != nil {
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

func TestDeploymentUpload(t *testing.T) {
	long := "Tool_" + strings.Repeat("X", 150) + ".json"
	full := bytes.Repeat([]byte(" "), 1<<20)
	copy(full, "{}")
	for _, tc := range []struct {
		action string
		fields map[string]string
		files  map[string][]byte
		valid  bool
	}{
		{"stage", nil, map[string][]byte{long: full}, true},
		{"config", map[string]string{"name": long}, nil, true},
		{"config", map[string]string{"name": "X" + long}, nil, false},
		{"stage", nil, map[string][]byte{"X" + long: full}, false},
		{"stage", nil, map[string][]byte{"Tool.tmod": {1}, "tool.tmod": {2}}, false},
		{"stage", nil, map[string][]byte{"Tool.tmod": nil}, false},
		{"stage", nil, nil, false},
		{"apply", nil, map[string][]byte{"Tool.tmod": {1}}, false},
		{"apply", map[string]string{"mode": "duels"}, nil, false},
		{"apply", map[string]string{"enabled": "false"}, nil, false},
		{"discard", map[string]string{"mod": ""}, nil, false},
	} {
		content, body := form(t, tc.action, "rev", tc.files, tc.fields)
		r := httptest.NewRequest("POST", "/deployments", body)
		r.Header.Set("Content-Type", content)
		d := change{upload: t.TempDir(), mode: "duels"}
		if err := d.read(r); (err == nil) != tc.valid {
			t.Errorf("%s fields %v, %d files: %v", tc.action, tc.fields, len(tc.files), err)
		}
		if tc.valid && (d.mode != "adventure" || d.revision != "rev" || d.action != tc.action) {
			t.Fatalf("unexpected form: %+v", d)
		}
	}
}

func deploymentFixture(t *testing.T) (Config, *Host, *fakeUnit, Client) {
	t.Helper()
	root := t.TempDir()
	cfg := Config{PackRoot: t.TempDir(), Generator: &worldgen.Host{Dir: root, Executable: filepath.Join(root, "unused")}}
	for i, id := range []string{"adventure-1", "adventure-2", "duels-1"} {
		dir := filepath.Join(root, id)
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
	t.Cleanup(host.Close)
	fake := stub(host)
	// Run the real streaming transport against an isolated loopback listener.
	server := httptest.NewServer(host)
	t.Cleanup(server.Close)
	client := Client{http: &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
	}}}}
	return cfg, host, fake, client
}

func TestManagedSaveLayout(t *testing.T) {
	cfg, _, _, _ := deploymentFixture(t)
	slot := cfg.Servers[0]
	dir := filepath.Dir(slot.WorldDir)
	for _, bad := range []struct {
		world string
		args  []string
	}{
		{filepath.Join(dir, "save", "Worlds"), []string{"-tmlsavedirectory", filepath.Join(dir, "save")}},
		{slot.WorldDir, []string{"-tmlsavedirectory", filepath.Join(dir, "other")}},
		{slot.WorldDir, []string{"-tmlsavedirectory", dir, "-tmlsavedirectory", dir}},
		{slot.WorldDir, nil},
	} {
		cfg.Servers[0].WorldDir = bad.world
		cfg.Servers[0].Launch.Args = bad.args
		if h, err := New(cfg); err == nil {
			h.Close()
			t.Fatalf("accepted invalid managed save %q with arguments %v", bad.world, bad.args)
		}
	}
}

func TestDeploymentLifecycle(t *testing.T) {
	cfg, host, fake, client := deploymentFixture(t)
	root := cfg.Generator.Dir
	var err error
	ctx := context.Background()
	send := func(code int, actor, action, revision string, files map[string][]byte) Deployment {
		t.Helper()
		var body io.Reader
		var content string
		if action != "" {
			content, body = form(t, action, revision, files, nil)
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
	if err := PreparePack(cfg, "adventure-1"); err != errUnseeded {
		t.Fatal("managed server accepted an incomplete import", err)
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
	send(409, admin, "apply", a.Revision, nil)
	host.servers[two.ID].pending = true
	send(409, admin, "apply", b.Revision, nil)
	host.servers[two.ID].pending = false
	c := send(200, admin, "apply", b.Revision, nil)
	if c.Staged != nil || c.Active.ID != b.Staged.ID || c.Servers[0].Installed.ID != a.Active.ID || c.History[0].Actor != admin {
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
	path := filepath.Join(root, one.ID)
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
	// Rejected mutations and package corruption must not change any game files.
	if err = os.WriteFile(filepath.Join(cfg.PackRoot, "adventure", "releases", f.Active.ID, "ModConfigs", atlas), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = installAssigned(cfg.PackRoot, two, ""); err == nil {
		t.Fatal("modified release accepted")
	}
	if data, _ := os.ReadFile(filepath.Join(root, two.ID, "ModConfigs", atlas)); !bytes.Equal(data, initial[atlas]) {
		t.Fatal("modified release installed")
	}
	if files, _ := os.ReadDir(cfg.PackRoot); len(files) != 1 {
		t.Fatal("temporary upload was retained")
	}
	if contents, _ := json.Marshal(f.History); strings.Contains(string(contents), "WorldWidth") {
		t.Fatal("raw file in history")
	}
}

func TestLegacyReleaseAssignments(t *testing.T) {
	dir := t.TempDir()
	active, older, oldest := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
	draft := strings.Repeat("d", 64)
	history := make([]Audit, 50)
	for i := range history {
		history[i] = Audit{Result: "staged", Release: draft}
	}
	history[45] = Audit{Result: "assigned", Release: active}
	history[46] = Audit{Result: "assigned", Release: "invalid"}
	history[47] = Audit{Result: "assigned", Release: older}
	history[48] = Audit{Result: "assigned", Release: active}
	history[49] = Audit{Result: "assigned", Release: oldest}
	data, err := json.Marshal(map[string]any{
		"revision": "legacy", "active": active, "history": history,
		"assigned": map[string]string{"adventure-1": older},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "index.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	check := func(want ...string) releaseIndex {
		t.Helper()
		index, err := loadIndex(dir)
		if err != nil || !slices.Equal(index.RecentAssignments, want) {
			t.Fatalf("assignments = %v, want %v, error %v", index.RecentAssignments, want, err)
		}
		return index
	}
	index := check(active, older, oldest)
	// This edit evicts the only audit entry for the oldest rollback.
	index.Staged = draft
	if err := index.save(dir, active, Audit{Result: "staged", Release: draft}); err != nil {
		t.Fatal(err)
	}
	index = check(active, older, oldest)
	index.Active, index.Staged = older, ""
	if err := index.save(dir, active, Audit{Result: "assigned", Release: older}); err != nil {
		t.Fatal(err)
	}
	check(older, active, oldest)
}

func TestOldPacksAreRemoved(t *testing.T) {
	cfg, _, _, client := deploymentFixture(t)
	const atlas = "AtlasGen_WorldConfig.json"
	send := func(action, revision string, files map[string][]byte) Deployment {
		t.Helper()
		content, body := form(t, action, revision, files, nil)
		view, _, err := client.Deploy(t.Context(), "adventure", "", content, body)
		if err != nil {
			t.Fatal(err)
		}
		return view
	}
	width := func(n int) map[string][]byte {
		return map[string][]byte{atlas: fmt.Appendf(nil, `{"General":{"WorldWidth":%d,"WorldHeight":1200}}`, n)}
	}
	files := width(4200)
	files["PvPAdventure.tmod"], files["AtlasGen.tmod"] = fixtureMod("PvPAdventure"), fixtureMod("AtlasGen")
	view := send("init", "", files)
	packs := []string{view.Active.ID}
	// This server never restarts, so it still needs the very first pack.
	if err := installAssigned(cfg.PackRoot, cfg.Servers[0], ""); err != nil {
		t.Fatal(err)
	}
	for n := range 5 {
		view = send("stage", view.Revision, width(4300+n))
		view = send("apply", view.Revision, nil)
		packs = append(packs, view.Active.ID)
	}
	// Every mutation reloads the index and prunes the release directory.
	// Push every assignment out of the audit log before checking rollback.
	for n := range 52 {
		view = send("stage", view.Revision, width(4400+n))
	}
	view = send("discard", view.Revision, nil)
	view = send("stage", view.Revision, width(4500))
	if len(view.History) != 50 || slices.ContainsFunc(view.History, func(a Audit) bool { return a.Result == "assigned" }) {
		t.Fatal("expected 50 draft actions in history")
	}
	want := map[string]bool{packs[0]: true, packs[3]: true, packs[4]: true, packs[5]: true, view.Staged.ID: true}
	dir := filepath.Join(cfg.PackRoot, "adventure", "releases")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !want[strings.TrimSuffix(e.Name(), ".json")] {
			t.Errorf("kept %s", e.Name())
		}
	}
	if len(entries) != 2*len(want) {
		t.Fatalf("expected %d packs with a manifest, got %d entries", len(want), len(entries))
	}
}

func TestDeploymentHistoryChanges(t *testing.T) {
	dir := t.TempDir()
	save := func(m packs.Manifest) string {
		t.Helper()
		if err := os.MkdirAll(releaseDir(dir, m.ID), 0700); err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(releaseDir(dir, m.ID)+".json", data, 0600); err != nil {
			t.Fatal(err)
		}
		return m.ID
	}
	first := packs.Mod{Name: "Tool", Version: "1.0", Hash: "a"}
	updated := packs.Mod{Name: "Tool", Version: "2.0", Hash: "b"}
	const config = "Tool_Options.json"
	empty := save(packs.Manifest{ID: strings.Repeat("a", 64)})
	added := save(packs.Manifest{ID: strings.Repeat("b", 64), Disabled: []packs.Mod{first}})
	changed := save(packs.Manifest{ID: strings.Repeat("c", 64), Disabled: []packs.Mod{updated}})
	configured := save(packs.Manifest{ID: strings.Repeat("d", 64), Disabled: []packs.Mod{updated},
		Configs: []string{config}, ConfigHashes: map[string]string{config: "new"}})
	legacy := save(packs.Manifest{ID: strings.Repeat("e", 64), Disabled: []packs.Mod{updated}, Configs: []string{config}})
	enabled := save(packs.Manifest{ID: strings.Repeat("f", 64), Mods: []packs.Mod{first}})
	for _, tc := range []struct {
		from, to, want string
	}{
		{empty, added, "Tool 1.0 off"},
		{added, changed, "Tool 2.0 off"},
		{changed, configured, config},
		{legacy, configured, ""},
		{enabled, empty, "Tool off"},
		{enabled, changed, "Tool 2.0 off"},
	} {
		got, err := changes(dir, tc.from, tc.to)
		if err != nil || strings.Join(got, ",") != tc.want {
			t.Errorf("got %v, %v, want %q", got, err, tc.want)
		}
	}
}

func TestDeploymentModAndConfigEdits(t *testing.T) {
	cfg, _, fake, client := deploymentFixture(t)
	send := func(code int, action, revision string, fields map[string]string, files map[string][]byte) Deployment {
		t.Helper()
		actor := "76561198000000001"
		if action == "init" {
			actor = ""
		}
		content, body := form(t, action, revision, files, fields)
		view, got, err := client.Deploy(context.Background(), "adventure", actor, content, body)
		if got != code || (err == nil) != (code == 200) {
			t.Fatalf("action %q expected %d, got %d: %v", action, code, got, err)
		}
		if action != "config" && view.Config != nil {
			t.Fatal("config leaked into mutation response")
		}
		return view
	}
	const config = "Tool_Options.json"
	original := `{"private":9007199254740993}`
	read := map[string]string{"name": config}
	disable := map[string]string{"mod": "Tool", "enabled": "false"}
	enable := map[string]string{"mod": "Tool", "enabled": "true"}
	a := send(200, "init", "", nil, map[string][]byte{
		"PvPAdventure.tmod": fixtureMod("PvPAdventure"),
		"AtlasGen.tmod":     fixtureMod("AtlasGen"), "AtlasGen_WorldConfig.json": []byte("{}"),
		"Tool.tmod": fixtureMod("Tool"), config: []byte(original),
	})
	for _, name := range []string{"PvPAdventure", "AtlasGen", "Unknown"} {
		send(409, "toggle", a.Revision, map[string]string{"mod": name, "enabled": "false"}, nil)
	}
	send(400, "toggle", a.Revision, map[string]string{"mod": "Tool"}, nil)
	send(400, "toggle", a.Revision, map[string]string{"mod": "Tool", "enabled": "yes"}, nil)
	send(400, "toggle", a.Revision, disable, map[string][]byte{config: []byte("{}")})
	send(400, "config", a.Revision, map[string]string{"name": "../" + config}, nil)
	send(400, "config", a.Revision, map[string]string{"name": "Tool.tmod"}, nil)
	send(400, "config", a.Revision, map[string]string{"name": config, "revision": a.Revision}, nil)
	send(400, "discard", a.Revision, read, nil)
	send(409, "config", a.Revision, map[string]string{"name": "Tool_Absent.json"}, nil)
	v := send(200, "config", a.Revision, read, nil)
	if v.Config == nil || v.Config.Name != config || v.Config.Raw != original || v.Revision != a.Revision || len(v.History) != 1 {
		t.Fatal("unexpected active config read")
	}
	b := send(200, "toggle", a.Revision, disable, nil)
	if b.Active.ID != a.Active.ID || b.Staged == nil || len(b.Staged.Disabled) != 1 || b.Staged.Disabled[0].Name != "Tool" ||
		b.History[0].Action != "disable" || b.History[0].Files[0] != "Tool.tmod" || len(b.History) != 2 {
		t.Fatal(b)
	}
	send(409, "config", a.Revision, read, nil)
	send(409, "toggle", a.Revision, enable, nil)
	c := send(200, "toggle", b.Revision, enable, nil)
	if c.Staged != nil || c.Active.ID != a.Active.ID || c.History[0].Action != "enable" {
		t.Fatal(c)
	}
	d := send(200, "toggle", c.Revision, disable, nil)
	// Escaping this valid JSON text for transport expands it beyond 4 MiB.
	edited := `{"private":"` + strings.Repeat("<", 800000) + `"}`
	e := send(200, "stage", d.Revision, nil, map[string][]byte{config: []byte(edited)})
	if len(a.Active.ConfigHashes[config]) != 64 || e.Staged.ConfigHashes[config] == a.Active.ConfigHashes[config] ||
		e.Staged.ConfigHashes["AtlasGen_WorldConfig.json"] != a.Active.ConfigHashes["AtlasGen_WorldConfig.json"] {
		t.Fatal("inconsistent config hashes")
	}
	v = send(200, "config", e.Revision, read, nil)
	if v.Config == nil || v.Config.Raw != edited || v.Revision != e.Revision || len(v.History) != len(e.History) {
		t.Fatal("staged config read changed revision, history or contents")
	}
	f := send(200, "apply", e.Revision, nil, nil)
	if len(f.Active.Disabled) != 1 {
		t.Fatal("unexpected active pack", f)
	}
	if got := strings.Join(f.History[0].Files, ","); got != "Tool off,"+config {
		t.Fatal("unexpected changes in history", got)
	}
	if err := installAssigned(cfg.PackRoot, cfg.Servers[0], ""); err != nil {
		t.Fatal(err)
	}
	status, _, err := client.Deploy(context.Background(), "adventure", "76561198000000001", "", nil)
	if err != nil || status.Config != nil || status.Servers[0].Installed == nil || len(status.Servers[0].Installed.Disabled) != 1 {
		t.Fatal("unexpected overview", err)
	}
	if data, err := json.Marshal(status); err != nil || bytes.Contains(data, []byte("private")) || fake.operations() != "" {
		t.Fatal("config leaked or server interrupted")
	}

	// A new mod that is then disabled still changes the inventory. Keep it
	// in the draft until discarded, even when enabled.json matches active.
	add := map[string][]byte{"Accessory.tmod": fixtureMod("Accessory")}
	off := map[string]string{"mod": "Accessory", "enabled": "false"}
	on := map[string]string{"mod": "Accessory", "enabled": "true"}
	added := send(200, "stage", f.Revision, nil, add)
	hidden := send(200, "toggle", added.Revision, off, nil)
	if hidden.Staged == nil || len(hidden.Staged.Disabled) != 2 || hidden.Staged.ID == f.Active.ID {
		t.Fatal("disabled addition lost from draft")
	}
	discarded := send(200, "discard", hidden.Revision, nil, nil)
	if discarded.Staged != nil || discarded.Active.ID != f.Active.ID {
		t.Fatal("disabled-only draft was not discarded")
	}

	// Upload appends Accessory after PvPAdventure, creating an unsorted list.
	// Re-enabling the mod must recover the exact active content ID.
	added = send(200, "stage", discarded.Revision, nil, add)
	deployed := send(200, "apply", added.Revision, nil, nil)
	if got := deployed.History[0].Files; len(got) != 1 || !strings.HasPrefix(got[0], "Accessory ") {
		t.Fatal("unexpected changes in history", got)
	}
	hidden = send(200, "toggle", deployed.Revision, off, nil)
	reverted := send(200, "toggle", hidden.Revision, on, nil)
	if reverted.Staged != nil || reverted.Active.ID != deployed.Active.ID {
		t.Fatal("toggle left a draft that only differs in enabled.json order")
	}
}

func TestPruneWaitsForAllServerStorage(t *testing.T) {
	cfg, host, _, _ := deploymentFixture(t)
	dir := filepath.Join(cfg.PackRoot, "adventure")
	idx := releaseIndex{Active: strings.Repeat("b", 64)}
	old := strings.Repeat("a", 64)
	path := releaseDir(dir, old)
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".json", []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	check := func(want bool) {
		t.Helper()
		host.prune("adventure", dir, idx)
		for _, file := range []string{path, path + ".json"} {
			if _, err := os.Stat(file); want && err != nil || !want && !os.IsNotExist(err) {
				t.Fatalf("%s retained=%t, stat: %v", file, want, err)
			}
		}
	}
	save := filepath.Dir(cfg.Servers[1].WorldDir)
	mods := filepath.Join(save, "Mods")
	marker := filepath.Join(save, installedFile)
	if err := os.Mkdir(mods, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte(old), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(save, save+".offline"); err != nil {
		t.Fatal(err)
	}
	check(true)
	if err := os.Rename(save+".offline", save); err != nil {
		t.Fatal(err)
	}
	check(true)
	if err := os.WriteFile(marker, []byte("truncated"), 0600); err != nil {
		t.Fatal(err)
	}
	check(true)
	if err := os.WriteFile(marker, []byte(idx.Active), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(mods); err != nil {
		t.Fatal(err)
	}
	check(true)
	if err := os.WriteFile(mods, []byte("unreadable directory"), 0600); err != nil {
		t.Fatal(err)
	}
	check(true)
	if err := os.Remove(mods); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(mods, 0700); err != nil {
		t.Fatal(err)
	}
	check(false)
}
